// Port of mj-profile-catalog/src/profile_catalog.rs.

// One daemon-owned cache, warmed independently of settings and tool calls.
// Entries belong to configured profile identities, never a shared
// generation. Every reader joins the owner's attempt; only its supervisor
// retries failures.
//
// Name collisions and renames: Rust's `Attempt` (a `futures::Shared` boxed
// future) is probeAttempt, so the `attempt` method keeps its name; the
// `home_edit_retry_wait` method is editRetryWait beside the
// homeEditRetryWait field it reads. `(String, HarnessKind)` pairs are
// ProfileCandidate. Rust's associated functions without a receiver are
// package functions: `ProfileCatalog::new` is NewProfileCatalog,
// `new_with_config_path` NewProfileCatalogWithConfigPath, `build`
// BuildProfileCatalog, `with_probe` NewProfileCatalogWithProbe and
// `persist_legacy_review_to` persistLegacyReviewTo.
//
// The `#[cfg(test)]` fixture probes `flag_probe` and `gated_probe` belong in
// this file's tests.

package profilecatalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// ProbeRun is the work a probe hands back, run when the attempt that holds
// it first runs (Rust: the boxed future a probe returns, polled from then).
// ctx is the cancellation of the definition the probe runs for; its end
// stands for Rust dropping the future.
type ProbeRun func(ctx context.Context) (core.ProfileConfig, error)

// Probe discovers a profile's default choices (Rust: `dyn Fn(String) ->
// BoxFuture<Result<ProfileConfig>>`, hidden from the docs; tests and the
// daemon's tests inject one). As in Rust, the catalog calls it when it
// builds an attempt, under the catalog's lock, and runs what it returns when
// the attempt first runs. It must not call back into the catalog.
type Probe func(profile string) ProbeRun

// ModelProbe discovers a profile's choices with model selected.
type ModelProbe func(profile string, model string) ProbeRun

// NoticeCallback shows the person a message, in pieces so that each reader's
// language words it.
type NoticeCallback func(message l10n.Message)

// QuotaReports is the daemon's latest quota report per profile, shared with
// the daemon (Rust: `Arc<Mutex<QuotaReportMap>>`). Hold the mutex while
// reading or changing Reports.
type QuotaReports struct {
	sync.Mutex
	Reports accounts.QuotaReportMap
}

// ProfileCandidate is one configured profile and its harness (Rust: a
// `(String, HarnessKind)` pair).
type ProfileCandidate struct {
	ID   string
	Kind core.HarnessKind
}

// cacheKey is Rust's `CacheKey`, `(String, Option<String>)`: a profile
// identity and the model a model-specific entry describes. hasModel false is
// the identity's default entry (None), which orders before every model.
type cacheKey struct {
	identity string
	model    string
	hasModel bool
}

func newCacheKey(identity string, model *string) cacheKey {
	if model == nil {
		return cacheKey{identity: identity}
	}
	return cacheKey{identity: identity, model: *model, hasModel: true}
}

// modelOption is the key's model as Rust's Option: nil for the default
// entry.
func (k cacheKey) modelOption() *string {
	if !k.hasModel {
		return nil
	}
	model := k.model
	return &model
}

// compareCacheKeys orders keys as Rust orders the tuple: by identity, then
// None before Some, then by model.
func compareCacheKeys(a, b cacheKey) int {
	if order := cmp.Compare(a.identity, b.identity); order != 0 {
		return order
	}
	if a.hasModel != b.hasModel {
		if a.hasModel {
			return 1
		}
		return -1
	}
	return cmp.Compare(a.model, b.model)
}

// sortedCacheKeys is m's keys in Rust's BTreeMap order.
func sortedCacheKeys[V any](m map[cacheKey]V) []cacheKey {
	return slices.SortedFunc(maps.Keys(m), compareCacheKeys)
}

// debugModel is a key's model as Rust's `{:?}` writes an Option<String>.
func debugModel(key cacheKey) string {
	if !key.hasModel {
		return "None"
	}
	return fmt.Sprintf("Some(%q)", key.model)
}

// quotaReportWait is how long the legacy upgrade waits for every offering
// profile's first quota report before treating profiles without one as
// subscriptions.
const quotaReportWait = 30 * time.Second

// refreshCheckInterval is how often ready entries are checked against the
// choice lifetime. An entry is probed again at most this long after it
// expires.
const refreshCheckInterval = 5 * 60 * time.Second

// homeWatchInterval is how often the owner checks every distinct profile
// home for catalog-input edits. A pass stats the three inputs per home and
// reads a file only when its stat changed or the file may have been written
// inside one mtime tick of the last pass, so the steady state does no file
// I/O beyond the stats.
const homeWatchInterval = 30 * time.Second

// homeEditRetryWait is how long after a failed re-probe the home watch tries
// the same edit again. Matches the expiry refresh cadence: a failure that
// persists, such as a full disk, is retried rarely rather than every
// pass.
const homeEditRetryWait = 5 * 60 * time.Second

// recentEditWindow: a file written more recently than this is re-hashed on
// every pass, even when its stat matches the stored one: filesystems with
// one-second mtime granularity can hide a same-length rewrite inside an
// unchanged (mtime, size) pair, and the recency read catches it on the next
// pass.
const recentEditWindow = 2 * 30 * time.Second

// fileStat is one watched input's cheap identity.
type fileStat struct {
	// Switching between inherited and local instructions can preserve size and mtime.
	path string
	// mtime is the modification time in Unix nanoseconds; hasMtime false is
	// Rust's None, for a platform that reports none.
	mtime    int64
	hasMtime bool
	size     uint64
}

// watchedInputKind is the variant of a watchedInput (Rust enum
// `WatchedInput`).
type watchedInputKind int

const (
	// watchedMissing is an absent file.
	watchedMissing watchedInputKind = iota
	// watchedUnreadable is present, but not a readable regular file: a
	// directory, a FIFO or other special file, or a file whose permissions
	// forbid reading. Only regular files are ever read, so a FIFO cannot
	// stall a pass. It is never reused from the stat cache, so a fixed
	// permission is seen at once, and it digests apart from both Missing and
	// Regular.
	watchedUnreadable
	// watchedRegular carries its stat and the hash of its contents, taken
	// when the stat last changed or the file may have been rewritten inside
	// one mtime tick.
	watchedRegular
)

// watchedInput is one catalog input's observed state. stat and hash are
// meaningful only for watchedRegular.
type watchedInput struct {
	kind watchedInputKind
	stat fileStat
	hash [32]byte
}

// contentEq reports whether both are the same content. The stat is metadata:
// rewriting a file with identical bytes is no edit.
func (i watchedInput) contentEq(other watchedInput) bool {
	switch {
	case i.kind == watchedRegular && other.kind == watchedRegular:
		return i.hash == other.hash
	default:
		return i.kind == other.kind
	}
}

// Profiles sharing a directory can stage different Codex overlays.
type homeKey struct {
	path    string
	kind    core.HarnessKind
	overlay string
}

func (home homeKey) inputNames() []string {
	names := home.kind.CatalogInputPaths()
	if home.overlay != "" {
		names = append(names, home.overlay)
	}
	return names
}

// homeFiles is the observed catalog-input state of one home. The digest
// compares content, not metadata: rewriting a file with identical bytes only
// refreshes the stat, so it never registers as an edit.
type homeFiles struct {
	// inputs follows the order of homeKey.inputNames.
	inputs []watchedInput
	digest [32]byte
}

// probeOutcome is what one probe answers, and the catalog-input digest of
// the profile home as the probe started — what its staged copy was cut
// from. Recorded when the probe succeeds, so the home watch compares what
// the catalog serves against what it was built from, never against when the
// probe finished.
//
// probed is whether the harness ran, and failure the failed probe that
// out-of-date cached choices hide; both feed the failure reports.
type probeOutcome struct {
	choices    core.ProfileConfig
	homeDigest *[32]byte
	probed     bool
	failure    *attemptError
}

// retryDelays are the delays before the owner of a failed entry tries
// again. Every attempt stages the profile and launches its harness, so a
// persistent failure such as a full disk is retried rarely. A changed
// definition or a session's report starts sooner.
var retryDelays = [6]time.Duration{
	1 * time.Second,
	5 * time.Second,
	30 * time.Second,
	60 * time.Second,
	5 * 60 * time.Second,
	15 * 60 * time.Second,
}

type failureCause int

const (
	transientFailure failureCause = iota
	authenticationFailure
	unsupportedDiscovery
)

// The login identifies a rejection for reporting. The full observation and
// home digest tell us whether a later probe would use different inputs.
type failureEpisode struct {
	cause      failureCause
	login      accounts.CredentialObservation
	homeDigest *[32]byte
}

func (e failureEpisode) sameCause(other *failureEpisode) bool {
	return other != nil && e.cause == other.cause && e.login.Credentials == other.login.Credentials
}

func (e failureEpisode) waitsForLogin() bool {
	return e.cause == authenticationFailure && e.login.Observable
}

// An external login keeps its backoff unless a configuration change
// selects different discovery inputs, e.g. switching from ADC to native.
func (e failureEpisode) needsCredentialCheck(def definition) bool {
	return e.cause == authenticationFailure && (e.login.Observable || e.login.EnvironmentChanged(def.config.Profiles[def.id]))
}

func (e failureEpisode) retriesOnTimer() bool {
	return e.cause != unsupportedDiscovery && !e.waitsForLogin()
}

// A failed attempt keeps one safe error for all readers. Diagnostics
// belong only in the failure report.
type attemptError struct {
	reason      error
	diagnostics string
	episode     failureEpisode
}

// transientDiscoveryError marks the error a reader gets for a failed attempt
// of the transient kind, which the catalog retries on its own.
type transientDiscoveryError struct{ error }

func (e transientDiscoveryError) Unwrap() error { return e.error }

// DiscoveryIsTransient reports whether err is a discovery failure the catalog
// retries on its own, as opposed to a lasting one (a rejected login, an
// unsupported machine) or an error that is not a failed attempt at all (a
// cancelled read).
func DiscoveryIsTransient(err error) bool {
	return errors.As(err, new(transientDiscoveryError))
}

// forReader is err, a reader's view of the failure, marked with its kind.
func (a *attemptError) forReader(err error) error {
	if a.episode.cause == transientFailure {
		return transientDiscoveryError{err}
	}
	return err
}

func newAttemptError(err error, homeDigest *[32]byte, login accounts.CredentialObservation) *attemptError {
	diagnostics, rejected, reason := safeDiscoveryFailure(err)
	episode := failureEpisode{cause: transientFailure, homeDigest: homeDigest}
	switch {
	case rejected:
		episode.cause, episode.login = authenticationFailure, login
	case DiscoveryIsUnsupported(err):
		episode.cause = unsupportedDiscovery
	}
	return &attemptError{reason: reason, diagnostics: diagnostics, episode: episode}
}

// probeAttempt is Rust's `Attempt`, a `futures::Shared` boxed future: one
// probe that runs at most once, started by whoever waits on it first, with
// every waiter sharing its result. Pointer identity is Rust's
// `Shared::ptr_eq`. Waiters share the outcome's slices and must not mutate
// them.
type probeAttempt struct {
	once    sync.Once
	run     func() (probeOutcome, *attemptError)
	done    chan struct{}
	outcome probeOutcome
	err     *attemptError
}

func newProbeAttempt(run func() (probeOutcome, *attemptError)) *probeAttempt {
	return &probeAttempt{run: run, done: make(chan struct{})}
}

// start runs the attempt on its own goroutine unless it already started,
// and returns the channel closed when it has finished.
func (a *probeAttempt) start() <-chan struct{} {
	a.once.Do(func() {
		go func() {
			a.outcome, a.err = a.run()
			close(a.done)
		}()
	})
	return a.done
}

// wait starts the attempt unless it already started and returns its
// result. ok is false when ctx ended first; the attempt carries on for its
// other waiters.
func (a *probeAttempt) wait(ctx context.Context) (outcome probeOutcome, failure *attemptError, ok bool) {
	select {
	case <-a.start():
		return a.outcome, a.err, true
	case <-ctx.Done():
		return probeOutcome{}, nil, false
	}
}

// startedAttempt is an attempt a lock holder claimed and must spawn once it
// releases the lock (Rust: a `(CacheKey, Attempt)` pair).
type startedAttempt struct {
	key     cacheKey
	attempt *probeAttempt
}

// entryKind is the variant of a cache entry.
type entryKind int

const (
	entryPending entryKind = iota
	entryReady
	entryFailed
)

// entry is Rust's `Entry` enum: Pending(attempt), Ready(choices) or
// Failed{attempt, retry_at}.
type entry struct {
	kind entryKind
	// attempt is the owning attempt of a Pending or Failed entry.
	attempt *probeAttempt
	// choices is a Ready entry's answer.
	choices core.ProfileConfig
	// retryAt is when the owner's backoff probes again; nil when nothing will
	// retry on its own.
	retryAt *time.Time
}

func (e entry) state() core.CapabilityState[core.ProfileConfig] {
	switch e.kind {
	case entryReady:
		return core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStateReady, Value: cloneChoices(e.choices)}
	case entryFailed:
		return core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStateFailed, Error: e.attempt.err.reason.Error()}
	case entryPending:
		return core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStatePending}
	}
	panic(fmt.Sprintf("unclassified cache entry kind %d", e.kind))
}

func (e entry) owns(attempt *probeAttempt) bool {
	return e.kind != entryReady && e.attempt == attempt
}

// definition is one configured profile identity's owner.
type definition struct {
	id string
	// config is the configuration the definition was claimed from, shared
	// and never mutated (Rust: `Arc<Config>`).
	config *core.Config
	// cancellation is a child of the catalog's (Rust: `child_token`).
	cancellation context.Context
	cancel       context.CancelFunc
	// Only Sync starts a credential watcher, on first live adoption.
	watching bool
	checking *credentialCheck
}

// A check belongs to the definition. Requests arriving during a read
// share one follow-up pass, so a change after the snapshot isn't lost.
type credentialCheck struct {
	done     chan struct{}
	next     *credentialCheck
	explicit bool
	requests int  // a cancelled synchronous waiter withdraws its request
	parked   bool // published by closing done
}

func (pass *credentialCheck) wanted() bool {
	return pass.requests > 0 || (pass.next != nil && pass.next.requests > 0)
}

// homeEditRetry is when the watch may launch the next re-probe for an
// identity whose edit re-probe failed, and the digest that failure was
// retrying (Rust: `(Instant, Option<[u8; 32]>)`).
type homeEditRetry struct {
	after time.Time
	armed *[32]byte
}

// inner is the catalog's state under its lock. Maps whose Rust iteration
// order matters are iterated in sorted key order (compareCacheKeys for
// cacheKey).
type inner struct {
	live        *core.Config
	publication *core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]
	definitions map[string]definition
	entries     map[cacheKey]entry
	// wanted is the models a configuration selected, by profile identity,
	// from every configuration ensured, live or draft. Their efforts are
	// discovered as soon as the profile lists them; other models wait for a
	// reader.
	wanted map[string]map[string]bool
	// refreshing is the probes replacing out-of-date ready entries, which
	// stay served until a probe succeeds.
	refreshing map[cacheKey]*refreshOwner
	// failures includes refresh failures hidden by ready entries. Pointer
	// identity fences an observation against a later probe's failure.
	failures map[cacheKey]*failureEpisode
	// homeStats is the catalog-input state of each watched home, a pure
	// polling optimization: content hashes are reused while a file's stat
	// holds, so a pass that no edit touched reads no file.
	homeStats map[homeKey]homeFiles
	// homeSettled is the catalog-input digest each served entry was probed
	// from, recorded when that entry's probe succeeds. The home watch
	// compares every served entry of an identity against the current files,
	// so one entry's failed re-probe cannot hide behind a sibling's success:
	// the failed entry keeps its older digest and stays stale.
	homeSettled map[cacheKey][32]byte
	// homeEditRetryAfter is when the watch may launch the next re-probe for
	// an identity whose edit re-probe failed, and the digest that failure
	// was retrying. A pass whose current digest differs from the armed one
	// is a fresh edit: it bypasses the window, which a launch then re-arms
	// against the new digest. Bounded like the expiry refresh: a persistent
	// failure is retried rarely, not every pass.
	homeEditRetryAfter map[string]homeEditRetry
}

// reportProbeResult reports what a finished probe says about its entry's
// failure episode.
func (c *ProfileCatalog) reportProbeResult(in *inner, key cacheKey, outcome probeOutcome, failure *attemptError) {
	if failure == nil {
		failure = outcome.failure
	}
	wasWaiting := in.waitingForLogin(key)
	if failure != nil || outcome.probed {
		in.reportProbe(key, failure)
	}
	if wasWaiting || (failure != nil && failure.episode.needsCredentialCheck(in.definitions[key.identity])) {
		// Reconcile a change missed during a pending probe or cache read,
		// and disarm the timer when the last rejection clears.
		c.CredentialsChanged()
	}
}

// reportProbe logs a change in an entry's failure episode, once: a failure
// that starts, changes cause or rejects a different login, then recovery.
// A continuing failure is debug-level. The report carries the
// worker's diagnostics, which the entry's client-visible message does not.
func (in *inner) reportProbe(key cacheKey, failure *attemptError) {
	definition := in.definitions[key.identity]
	profile := definition.id
	harness := definition.config.Profiles[profile].Kind
	if failure == nil {
		if _, ongoing := in.failures[key]; ongoing {
			delete(in.failures, key)
			slog.Info("profile discovery recovered", "profile_id", profile, "harness", harness, "model", debugModel(key))
		}
		return
	}
	previous := in.failures[key]
	episode := &failure.episode
	repeated := episode.sameCause(previous)
	if episode.cause == authenticationFailure {
		// Default and model refreshes can reject the same login together.
		for other, ongoing := range in.failures {
			if other.identity == key.identity && episode.sameCause(ongoing) {
				repeated = true
				break
			}
		}
	}
	in.failures[key] = episode
	switch {
	case repeated:
		slog.Debug("profile discovery still failing", "profile_id", profile, "harness", harness, "model", debugModel(key), "error", failure.reason.Error(), "diagnostics", failure.diagnostics)
	case episode.waitsForLogin():
		slog.Warn("profile discovery waiting for new credentials", "profile_id", profile, "harness", harness, "model", debugModel(key), "error", failure.reason.Error())
	case episode.retriesOnTimer():
		slog.Warn("profile discovery failed", "profile_id", profile, "harness", harness, "model", debugModel(key), "error", failure.reason.Error(), "diagnostics", failure.diagnostics)
	default:
		slog.Info("profile capabilities stay unknown", "profile_id", profile, "harness", harness, "model", debugModel(key), "error", failure.reason.Error(), "diagnostics", failure.diagnostics)
	}
}

// probesAutomatically reports whether background work (periodic refresh,
// home watching) may probe def's profile. A retained definition keeps the
// configuration it was built from, so ask the live one: disabling a profile
// ends its automatic probes even while its definition serves explicit
// requests.
func (in *inner) probesAutomatically(def *definition) bool {
	config := in.live
	if config == nil {
		config = def.config
	}
	_, enabled := config.EnabledProfile(def.id)
	return enabled
}

// retryableFailures are the failed entries a retry could still fix, each with
// the attempt that failed. A reader of the home takes this before it reads
// the home, so what it observed can only replace the failures it was
// observed against, never a newer failure of a later attempt.
func (in *inner) retryableFailures() []failedAttempt {
	var failures []failedAttempt
	for _, key := range sortedCacheKeys(in.entries) {
		if e := in.entries[key]; e.kind == entryFailed && (e.retryAt != nil || in.waitingForLogin(key)) {
			failures = append(failures, failedAttempt{key: key, attempt: e.attempt, digest: in.failures[key].homeDigest})
		}
	}
	return failures
}

// failedAttempt records the attempt and home observed before a watch pass.
type failedAttempt struct {
	key     cacheKey
	attempt *probeAttempt
	digest  *[32]byte
}

// convergedAtOneDigest reports whether every non-Failed entry of identity
// carries a settled digest, all identical: the identity's served answers all
// describe one home state, so nothing is left retrying. A still-failing
// entry keeps its older digest and leaves the identity pending.
func (in *inner) convergedAtOneDigest(identity string) bool {
	var first *[32]byte
	for key, e := range in.entries {
		if key.identity != identity || e.kind == entryFailed {
			continue
		}
		digest, ok := in.homeSettled[key]
		if !ok || (first != nil && digest != *first) {
			return false
		}
		first = &digest
	}
	return true
}

// modelOffer is the model offer of the profile identity names: the live
// configuration's when it has that profile, else the latest draft's. Read
// at publication, so an edit applies without rediscovery.
func (in *inner) modelOffer(identity string) core.ModelOffer {
	if _, profile, ok := in.liveProfile(identity); ok {
		return profile.ModelOffer()
	}
	if def, ok := in.definitions[identity]; ok {
		if profile, ok := def.config.Profiles[def.id]; ok {
			return profile.ModelOffer()
		}
	}
	return core.ModelOffer{}
}

// liveProfile is the live configuration's profile that identity names.
func (in *inner) liveProfile(identity string) (string, core.HarnessProfile, bool) {
	if in.live != nil {
		for _, id := range slices.Sorted(maps.Keys(in.live.Profiles)) {
			profile := in.live.Profiles[id]
			if profile.CapabilitiesKey(id) == identity {
				return id, profile, true
			}
		}
	}
	return "", core.HarnessProfile{}, false
}

// catalogProbe is the probe pair a test catalog answers from instead of
// discovery (Rust: `Option<(Arc<Probe>, Arc<ModelProbe>)>`).
type catalogProbe struct {
	probe      Probe
	modelProbe ModelProbe
}

// ProfileCatalog is the daemon's one capability cache. Use it through a
// pointer; the zero value is not ready.
type ProfileCatalog struct {
	cancellation context.Context
	mu           sync.Mutex
	inner        inner
	publisherMu  sync.Mutex
	publisher    func()
	noticeMu     sync.Mutex
	notice       NoticeCallback
	// revisions is tokio's watch channel of the publication revision.
	revisions                  *async.WatchCell[uint64]
	credentialWake             async.WatchCell[struct{}]
	readCredentials            func(context.Context, string, *core.HarnessProfile) (accounts.CredentialObservation, error)
	legacyReviewUpgradeStarted atomic.Bool
	configPath                 *string
	// quotaReports is the daemon's latest quota report per profile. Without
	// it every profile counts as a subscription when the legacy upgrade
	// picks models.
	quotaReportsMu sync.Mutex
	quotaReports   *QuotaReports
	probe          *catalogProbe
	// homeEditRetryWait is how long the home watch waits before re-probing
	// an identity whose edit re-probe failed. Tests shorten this to observe
	// the retry.
	homeEditRetryWait time.Duration
}

// NewProfileCatalog is Rust's `ProfileCatalog::new`. cancellation is the
// daemon's shutdown token; every definition's token is its child.
func NewProfileCatalog(cancellation context.Context) *ProfileCatalog {
	return &ProfileCatalog{
		cancellation:      cancellation,
		revisions:         async.NewWatchCell[uint64](0),
		readCredentials:   accounts.ProfileCredentialFingerprint,
		homeEditRetryWait: homeEditRetryWait,
	}
}

// NewProfileCatalogWithConfigPath is a catalog that may persist the legacy
// review upgrade to configPath.
func NewProfileCatalogWithConfigPath(cancellation context.Context, configPath string) *ProfileCatalog {
	catalog := NewProfileCatalog(cancellation)
	catalog.configPath = &configPath
	return catalog
}

func (c *ProfileCatalog) SetPublisher(publisher func()) {
	c.publisherMu.Lock()
	defer c.publisherMu.Unlock()
	c.publisher = publisher
}

func (c *ProfileCatalog) SetQuotaReports(reports *QuotaReports) {
	c.quotaReportsMu.Lock()
	defer c.quotaReportsMu.Unlock()
	c.quotaReports = reports
}

// billingAmong is the profiles in profiles billed per use, and those whose
// billing is not known yet: no report classifies them and their harness
// does not decide. The upgrade writes its choice once, so it waits briefly
// for reports to arrive and refuses to guess afterwards. Without a report
// source (no daemon), every profile counts as a subscription.
func (c *ProfileCatalog) billingAmong(profiles []ProfileCandidate) (priced map[string]bool, unknown map[string]bool) {
	c.quotaReportsMu.Lock()
	reports := c.quotaReports
	c.quotaReportsMu.Unlock()
	priced, unknown = map[string]bool{}, map[string]bool{}
	if reports == nil {
		return priced, unknown
	}
	reports.Lock()
	defer reports.Unlock()
	for _, profile := range profiles {
		var report *wiretypes.ProfileQuota
		if publication, ok := reports.Reports[profile.ID]; ok {
			report = publication.Report
		}
		switch wiretypes.ProfileQuotaBillingFor(profile.Kind, report) {
		case wiretypes.QuotaBillingUsage:
			priced[profile.ID] = true
		case wiretypes.QuotaBillingSubscription:
		case wiretypes.QuotaBillingUnknown:
			unknown[profile.ID] = true
		}
	}
	return priced, unknown
}

func (c *ProfileCatalog) SetNotice(notice NoticeCallback) {
	c.noticeMu.Lock()
	defer c.noticeMu.Unlock()
	c.notice = notice
}

// currentNotice is the notice callback, if one is set.
func (c *ProfileCatalog) currentNotice() NoticeCallback {
	c.noticeMu.Lock()
	defer c.noticeMu.Unlock()
	return c.notice
}

// Revision counts the publications so far. It changes whenever what the
// catalog offers may have: a reader that decided on a failed read compares it
// to know when to read again.
func (c *ProfileCatalog) Revision() uint64 { return c.revisions.Borrow() }

func (c *ProfileCatalog) publish() {
	// The increment happens under the cell's lock, so two concurrent
	// publishes never store the same revision: a reader that compared
	// revisions sees every publication.
	c.revisions.SendModify(func(revision *uint64) { *revision++ })
	c.publisherMu.Lock()
	publisher := c.publisher
	c.publisherMu.Unlock()
	if publisher != nil {
		publisher()
	}
}

// revisionReceiver is a tokio watch::Receiver on the catalog's publication
// revisions: changed is closed by the first publish after the receiver last
// caught up.
type revisionReceiver struct {
	watch   *async.WatchCell[uint64]
	changed <-chan struct{}
	stop    func()
}

// subscribe is Rust's `revisions.subscribe()`: every publish so far counts
// as seen.
func (c *ProfileCatalog) subscribe() *revisionReceiver {
	changed, stop := c.revisions.Subscribe()
	return &revisionReceiver{watch: c.revisions, changed: changed, stop: stop}
}

// caughtUp marks every publish so far as seen, once changed has fired, so
// the next wait observes only later publishes.
func (r *revisionReceiver) caughtUp() {
	r.stop()
	r.changed, r.stop = r.watch.Subscribe()
}

// close withdraws the receiver (Rust: dropping it).
func (r *revisionReceiver) close() { r.stop() }

// Snapshot is the published capability snapshot, built on first read after
// a change and shared until the next one.
func (c *ProfileCatalog) Snapshot() core.SharedSnapshot[core.ProfileCapabilitiesSnapshot] {
	in, unlock := c.lock()
	defer unlock()
	if in.publication != nil {
		return *in.publication
	}
	profiles := make(map[string]core.ProfileCapabilities, len(in.definitions))
	for identity := range in.definitions {
		allowed := in.modelOffer(identity)
		choices := core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStatePending}
		if e, ok := in.entries[newCacheKey(identity, nil)]; ok {
			choices = e.state()
		}
		if choices.Kind == core.CapabilityStateReady {
			choices.Value = choices.Value.RestrictedTo(&allowed)
		}
		// Only models whose efforts were claimed are listed.
		efforts := map[string]core.CapabilityState[[]core.SessionConfigChoice]{}
		if choices.Kind == core.CapabilityStateReady {
			for _, model := range choices.Value.Models {
				value := model.Value
				e, ok := in.entries[newCacheKey(identity, &value)]
				if !ok {
					continue
				}
				var state core.CapabilityState[[]core.SessionConfigChoice]
				switch e.kind {
				case entryReady:
					state = core.CapabilityState[[]core.SessionConfigChoice]{Kind: core.CapabilityStateReady, Value: nonNilChoices(slices.Clone(e.choices.Efforts))}
				case entryFailed:
					state = core.CapabilityState[[]core.SessionConfigChoice]{Kind: core.CapabilityStateFailed, Error: e.attempt.err.reason.Error()}
				default:
					state = core.CapabilityState[[]core.SessionConfigChoice]{Kind: core.CapabilityStatePending}
				}
				efforts[value] = state
			}
		}
		profiles[identity] = core.ProfileCapabilities{Choices: choices, Efforts: efforts}
	}
	snapshot := core.NewSharedSnapshot(core.ProfileCapabilitiesSnapshot{Profiles: profiles})
	in.publication = &snapshot
	return snapshot
}

// nonNilChoices is choices with nil as a present empty list, as Rust's Vec
// serializes.
func nonNilChoices(choices []core.SessionConfigChoice) []core.SessionConfigChoice {
	if choices == nil {
		return []core.SessionConfigChoice{}
	}
	return choices
}

// Sync adopts config as the live configuration. Adoption keeps ready
// capability entries. A definition whose identity changed, or whose profile
// was enabled or disabled, is retired: its supervisors stop, and the next
// claim builds a fresh owner that reuses ready entries and retries failed
// ones.
func (c *ProfileCatalog) Sync(config *core.Config) {
	in, unlock := c.lock()
	first := in.live == nil
	changed := in.live == nil || !configsEqual(in.live, config)
	// The allow-list is applied when the snapshot is built, so a cached
	// snapshot would keep serving the old one.
	if in.live == nil || !modelOffersByProfileEqual(in.live, config) {
		in.publication = nil
	}
	if old := in.live; old != nil {
		for id, profile := range old.Profiles {
			identity := profile.CapabilitiesKey(id)
			updated, err := config.NamedProfile(id)
			if err != nil || updated.CapabilitiesKey(id) != identity || updated.Enabled != profile.Enabled {
				if def, ok := in.definitions[identity]; ok {
					def.cancel()
				}
			}
		}
	}
	live := cloneConfig(config)
	in.live = &live
	started := c.claimEnabled(in, &live, true)
	unlock()
	if first {
		c.startRefreshing()
		c.startWatchingHomes()
	}
	// The same secret name may now resolve to a different key.
	c.CredentialsChanged()
	if config.Review.IsLegacy() && c.configPath != nil && !c.legacyReviewUpgradeStarted.Swap(true) {
		go c.upgradeLegacyReviewUntilDone()
	}
	c.launchClaims(started)
	if changed {
		c.publish()
	}
}

// upgradeLegacyReviewUntilDone retries the legacy review upgrade with a
// growing delay until it completes or the catalog shuts down.
func (c *ProfileCatalog) upgradeLegacyReviewUntilDone() {
	for attempt := 1; ; attempt++ {
		err := c.upgradeLegacyReview(c.cancellation, attempt)
		if c.cancellation.Err() != nil || err == nil {
			return
		}
		slog.Warn("legacy review autoconfiguration did not complete", "attempt", attempt, "error", err.Error())
		timer := time.NewTimer(min(time.Duration(attempt)*5*time.Second, 300*time.Second))
		select {
		case <-c.cancellation.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *ProfileCatalog) upgradeLegacyReview(ctx context.Context, attempt int) error {
	_ = attempt
	discoveryConfig, err := c.Live()
	if err != nil {
		return err
	}
	definitions := upgradeDefinitions(&discoveryConfig)
	if discoveryConfig.Review.Legacy == nil {
		return errors.New("review is no longer legacy")
	}
	legacy := core.DeepClone(*discoveryConfig.Review.Legacy)
	harnesses, err := c.Candidates()
	if err != nil {
		return err
	}
	ids := make([]string, len(harnesses))
	for index, harness := range harnesses {
		ids[index] = harness.ID
	}
	// Each profile has its own deadline so one stuck probe cannot hide
	// results from profiles that answered. Partial results remain transient
	// until all profiles answer or the retry budget is exhausted.
	type discovered struct {
		choices  core.ProfileConfig
		err      error
		timedOut bool
	}
	results := make([]discovered, len(ids))
	var waiting sync.WaitGroup
	for index, id := range ids {
		waiting.Go(func() {
			deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			choices, err := c.liveCapabilities(deadline, id, nil)
			timedOut := err != nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(deadline.Err(), context.DeadlineExceeded)
			results[index] = discovered{choices: choices, err: err, timedOut: timedOut}
		})
	}
	waiting.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	omitted := []string{}
	available := []accounts.AvailableProfile{}
	for index, id := range ids {
		result := results[index]
		switch {
		case result.timedOut:
			slog.Warn("profile discovery timed out during legacy review upgrade", "profile_id", id)
			omitted = append(omitted, id)
		case result.err != nil:
			slog.Warn("profile discovery failed during legacy review upgrade", "profile_id", id, "error", result.err.Error())
			omitted = append(omitted, id)
		default:
			available = append(available, accounts.AvailableProfile{ID: id, Harness: discoveryConfig.Profiles[id].Kind, Choices: result.choices})
		}
	}
	pinnedAvailable := legacy.Profile != nil && slices.ContainsFunc(available, func(profile accounts.AvailableProfile) bool {
		return profile.ID == *legacy.Profile
	})
	if len(omitted) > 0 && !pinnedAvailable {
		return fmt.Errorf("legacy review upgrade waiting for profiles: %s", strings.Join(omitted, ", "))
	}
	offering := []ProfileCandidate{}
	for _, harness := range harnesses {
		if slices.ContainsFunc(available, func(profile accounts.AvailableProfile) bool { return profile.ID == harness.ID }) {
			offering = append(offering, harness)
		}
	}
	deadline := time.Now().Add(quotaReportWait)
	var usagePriced, unclassified map[string]bool
	for {
		priced, unknown := c.billingAmong(offering)
		if len(unknown) == 0 || !time.Now().Before(deadline) {
			usagePriced, unclassified = priced, unknown
			break
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	// A profile with no quota report yet may be a paid API. Persisting a
	// guess would keep its models in the reviewers for good, so wait for a
	// later attempt whenever such a profile offers a drafted family.
	waitingFor := accounts.UnclassifiedInDraft(&legacy, available, usagePriced, unclassified)
	if len(waitingFor) > 0 {
		return fmt.Errorf("legacy review upgrade waiting for quota reports: %s", strings.Join(waitingFor, ", "))
	}
	reviewers, known, adjustments := accounts.UpgradeReviewers(ctx, &legacy, available, usagePriced,
		func(ctx context.Context, profile, model string) (core.ProfileConfig, error) {
			return c.ModelCapabilities(ctx, profile, model)
		})
	if !known {
		return errors.New("reviewer efforts remain unknown")
	}
	disableAuto := len(reviewers) == 0
	if disableAuto && (pinnedAvailable || len(omitted) > 0) {
		return errors.New("legacy review upgrade found no reviewers; waiting for matching models")
	}
	count := len(reviewers)
	var configuredNotice l10n.Message
	if len(reviewers) > 0 {
		// Each list is one message folded from its items, so an item's own
		// words ("default", "is not offered") are worded with the sentence.
		var rows, changes l10n.Message
		for index, choice := range reviewers {
			row := l10n.MsgC("reviewer effort", "%s default", choice.Model)
			if choice.Effort != nil {
				row = l10n.Msg("%s %s", choice.Model, *choice.Effort)
			}
			if index == 0 {
				rows = row
			} else {
				rows = l10n.Msg("%s, %s", rows, row)
			}
		}
		for index, adjustment := range adjustments {
			change := l10n.Msg("%s uses the default (%s is not offered)", adjustment.Model, adjustment.Requested)
			if adjustment.Used != nil {
				change = l10n.Msg("%s uses %s (%s is not offered)", adjustment.Model, *adjustment.Used, adjustment.Requested)
			}
			if index == 0 {
				changes = change
			} else {
				changes = l10n.Msg("%s; %s", changes, change)
			}
		}
		if len(adjustments) == 0 {
			configuredNotice = l10n.Msg("Code review reviewers were configured from your profiles: %s.", rows)
		} else {
			configuredNotice = l10n.Msg("Code review reviewers were configured from your profiles: %s; %s.", rows, changes)
		}
	}
	if c.configPath == nil {
		return errors.New("catalog has no config path for review upgrade")
	}
	wrote, err := persistLegacyReviewTo(*c.configPath, reviewers, disableAuto, definitions, &legacy)
	if err != nil {
		return err
	}
	if wrote {
		if disableAuto {
			message := l10n.Msg("Automatic code review was turned off: none of your profiles offers a model Autoconfigure supports. Choose reviewers in Settings › Code Review.")
			slog.Warn("automatic code review was turned off; no profile offers a supported model")
			if notice := c.currentNotice(); notice != nil {
				notice(message)
			}
		}
		if !configuredNotice.IsZero() {
			if notice := c.currentNotice(); notice != nil {
				notice(configuredNotice)
			}
		}
		slog.Info("persisted legacy Auto review configuration to config.toml", "count", count)
	}
	return nil
}

// persistLegacyReviewTo is Rust's `ProfileCatalog::persist_legacy_review_to`.
func persistLegacyReviewTo(path string, reviewers []core.SubagentChoice, disableAuto bool, definitions []upgradeDefinition, legacy *core.LegacyReview) (bool, error) {
	if len(reviewers) == 0 && !disableAuto {
		return false, errors.New("cannot persist an empty reviewer upgrade")
	}
	if reviewers == nil {
		reviewers = []core.SubagentChoice{}
	}
	_, wrote, err := core.ConfigUpdateTo(path, func(config *core.Config) (bool, error) {
		if !config.Review.IsLegacy() {
			return false, nil
		}
		if !reflect.DeepEqual(config.Review.Legacy, legacy) {
			return false, errors.New("legacy review settings changed during reviewer discovery")
		}
		if !upgradeDefinitionsEqual(upgradeDefinitions(config), definitions) {
			return false, errors.New("profile definitions changed during reviewer discovery")
		}
		// With no reviewers to choose, clearing the pending request is what
		// turns review off.
		config.Review.Reviewers = reviewers
		config.Review.ClearLegacy()
		return true, nil
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// Ensure claims new definitions, default probes and the efforts of the
// models config selects under one lock. A Settings draft uses this same
// path without becoming the live configuration.
func (c *ProfileCatalog) Ensure(config *core.Config) {
	ensured := cloneConfig(config)
	in, unlock := c.lock()
	started := c.claimEnabled(in, &ensured, false)
	unlock()
	c.launchClaims(started)
}

func (c *ProfileCatalog) claimEnabled(in *inner, shared *core.Config, adopt bool) []startedAttempt {
	var started []startedAttempt
	for _, id := range slices.Sorted(maps.Keys(shared.Profiles)) {
		profile := shared.Profiles[id]
		if !profile.Enabled {
			// Only adoption updates an existing disabled owner. Its next
			// named read must use the new secrets, without warming it now.
			if adopt {
				if def, identity, ok := in.liveDefinition(id); ok {
					def.config = shared
					in.definitions[identity] = def
				}
			}
			continue
		}
		identity := profile.CapabilitiesKey(id)
		wanted := in.wanted[identity]
		if wanted == nil {
			wanted = map[string]bool{}
			in.wanted[identity] = wanted
		}
		for _, model := range shared.SelectedModels(id) {
			wanted[model] = true
		}
		started = append(started, c.claimDefinition(in, shared, id, identity, adopt)...)
		if def := in.definitions[identity]; adopt && !def.watching {
			def.watching = true
			in.definitions[identity] = def
			go c.watchDefinitionCredentials(def.cancellation, identity)
		}
	}
	return started
}

// claimDefinition installs a missing owner or updates one during a warm pass.
// An identity the live configuration has probes with the live configuration:
// only adoption (adopt) replaces its owner's configuration, so a draft that
// shares the key, whose environment may resolve differently, never supplies
// a live probe's credentials.
func (c *ProfileCatalog) claimDefinition(in *inner, shared *core.Config, id, identity string, adopt bool) []startedAttempt {
	var started []startedAttempt
	if !adopt {
		if liveID, _, ok := in.liveProfile(identity); ok {
			shared, id = in.live, liveID
		}
	}
	if def, ok := in.definitions[identity]; ok {
		if def.cancellation.Err() == nil {
			// Keep successful entries and the in-flight attempt. A
			// failed owner's next retry uses refreshed credentials.
			modelsChanged := true
			if old, ok := def.config.Profiles[def.id]; ok {
				modelsChanged = !modelOffersEqual(old.ModelOffer(), shared.Profiles[id].ModelOffer())
			}
			def.config = shared
			in.definitions[identity] = def
			if modelsChanged {
				in.publication = nil
			}
			key := newCacheKey(identity, nil)
			if e, ok := in.entries[key]; ok && e.kind == entryReady {
				started = append(started, c.claimModels(in, &def, identity, &e.choices, in.settledDigest(key))...)
			}
			return started
		}
		for key, e := range in.entries {
			if key.identity == identity && e.kind != entryReady {
				delete(in.entries, key)
				delete(in.failures, key)
			}
		}
	}
	in.publication = nil
	cancellation, cancel := context.WithCancel(c.cancellation)
	def := definition{id: id, config: shared, cancellation: cancellation, cancel: cancel}
	key := newCacheKey(identity, nil)
	var attempt *probeAttempt
	if _, ok := in.entries[key]; !ok {
		attempt = c.attempt(&def, nil)
	}
	in.definitions[identity] = def
	if e, ok := in.entries[key]; ok && e.kind == entryReady {
		started = append(started, c.claimModels(in, &def, identity, &e.choices, in.settledDigest(key))...)
	}
	if attempt != nil {
		in.entries[key] = entry{kind: entryPending, attempt: attempt}
		started = append(started, startedAttempt{key: key, attempt: attempt})
	}
	return started
}

func (c *ProfileCatalog) launchClaims(started []startedAttempt) {
	if len(started) > 0 {
		c.publish()
	}
	for _, claimed := range started {
		c.spawn(claimed.key, claimed.attempt)
	}
}

// settledDigest is the digest key's entry was probed from, if one is
// recorded.
func (in *inner) settledDigest(key cacheKey) *[32]byte {
	digest, ok := in.homeSettled[key]
	if !ok {
		return nil
	}
	return &digest
}

func (in *inner) waitingForLogin(key cacheKey) bool {
	failure := in.failures[key]
	return failure != nil && failure.waitsForLogin()
}

// CredentialsChanged asks the catalog to check rejected credentials. A
// notification can cover several profiles (including a shared Keychain
// login), and can arrive after a newer change. Only accounts' observation
// of the current credential authorizes a retry.
func (c *ProfileCatalog) CredentialsChanged() {
	c.credentialWake.SendReplace(struct{}{})
}

// One watcher per definition keeps a blocked login read local to its owner.
// Subscribe before taking the snapshot so changes during a read coalesce
// into another pass. Never retain a config across adoption.
func (c *ProfileCatalog) watchDefinitionCredentials(ctx context.Context, identity string) {
	for ctx.Err() == nil {
		changed := c.credentialWake.Changed()
		in, unlock := c.lock()
		if ctx.Err() != nil {
			unlock()
			return
		}
		pass, start := c.requestCredentialCheck(in, identity, false)
		unlock()
		if start != nil {
			go start()
		}
		select {
		case <-ctx.Done():
			return
		case <-pass.done:
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if pass.parked {
			// Native login tools and other daemons may not notify us.
			timer = time.NewTimer(core.SyncInterval)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// requestCredentialCheck joins the definition's single reader under the
// catalog lock. Launch start after unlocking. The caller may stop waiting
// independently of the other readers.
func (c *ProfileCatalog) requestCredentialCheck(in *inner, identity string, explicit bool) (*credentialCheck, func()) {
	def := in.definitions[identity]
	if current := def.checking; current != nil {
		if current.next == nil {
			current.next = &credentialCheck{done: make(chan struct{})}
		}
		next := current.next
		next.explicit = next.explicit || explicit
		next.requests++
		return next, nil
	}
	pass := &credentialCheck{done: make(chan struct{}), explicit: explicit, requests: 1}
	def.checking = pass
	in.definitions[identity] = def
	ctx := def.cancellation
	return pass, func() {
		for cur := pass; cur != nil; cur = cur.next {
			cur.parked = c.checkCredentials(ctx, identity, cur)
			in, unlock := c.lock()
			close(cur.done)
			if ctx.Err() != nil {
				unlock()
				return
			}
			owner := in.definitions[identity]
			owner.checking = cur.next
			in.definitions[identity] = owner
			unlock()
		}
	}
}

// checkCredentials snapshots one owner's rejected entries. Only a named
// request can check a disabled or draft profile. A retired definition's
// context ends its wait, even when a file or database read cannot stop.
func (c *ProfileCatalog) checkCredentials(ctx context.Context, identity string, pass *credentialCheck) (parked bool) {
	in, unlock := c.lock()
	def := in.definitions[identity]
	if ctx.Err() != nil || !pass.wanted() || (!pass.explicit && !def.watching) {
		unlock()
		return false
	}
	checkHome := false
	var failures map[cacheKey]*failureEpisode
	for key, failure := range in.failures {
		if key.identity != identity || !failure.needsCredentialCheck(def) {
			continue
		}
		parked = parked || failure.waitsForLogin()
		if in.entries[key].kind != entryPending && in.refreshing[key] == nil {
			if failures == nil {
				failures = map[cacheKey]*failureEpisode{}
			}
			failures[key] = failure
			if !def.watching && failure.homeDigest != nil {
				checkHome = true
			}
		}
	}
	unlock()
	if len(failures) != 0 {
		_, err := core.SpawnBlockingIn(ctx, func() struct{} {
			c.reprobeChangedLogin(identity, def, failures, checkHome)
			return struct{}{}
		}).Join(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("could not check rejected profile credentials, will retry during credential sync", "profile_id", def.id)
		}
	}
	return parked
}

func (c *ProfileCatalog) reprobeChangedLogin(identity string, def definition, observed map[cacheKey]*failureEpisode, checkHome bool) {
	profile := def.config.Profiles[def.id]
	login, err := c.readCredentials(def.cancellation, def.id, &profile)
	if err != nil {
		slog.Debug("could not check rejected profile credentials", "profile_id", def.id)
	}
	// Only an explicit read checks homes without a live watcher.
	var digest *[32]byte
	if checkHome {
		digest = definitionHomeDigest(&def)
	}
	var started []startedAttempt
	var refreshes []*refreshOwner
	in, unlock := c.lock()
	// A newer adoption can change the resolved key without changing
	// identity. Its own notification checks the new configuration.
	if def.cancellation.Err() != nil || in.definitions[identity].config != def.config || !def.checking.wanted() {
		unlock()
		return
	}
	for key, failure := range observed {
		loginChanged := err == nil && login != failure.login
		homeChanged := digest != nil && failure.homeDigest != nil && *digest != *failure.homeDigest
		if (!loginChanged && !homeChanged) || in.failures[key] != failure {
			continue
		}
		switch in.entries[key].kind {
		case entryPending:
			// Another observer already claimed it.
		case entryFailed:
			started = append(started, c.claimReprobe(in, &def, key))
		case entryReady:
			if in.refreshing[key] == nil {
				refreshes = append(refreshes, c.claimRefresh(in, key, &def))
			}
		}
	}
	unlock()
	c.launchClaims(started)
	c.launchRefreshes(refreshes)
}

func (c *ProfileCatalog) claimReprobe(in *inner, def *definition, key cacheKey) startedAttempt {
	attempt := c.attemptRefresh(def, key.modelOption())
	in.entries[key] = entry{kind: entryPending, attempt: attempt}
	in.publication = nil
	return startedAttempt{key: key, attempt: attempt}
}

// RereadFailed reads a live profile's failed entries again, after a
// session's worker put choices in the profile cache that discovery reads
// first. A replaced entry ends its old supervisor, which no longer owns it.
func (c *ProfileCatalog) RereadFailed(profileID string) {
	in, unlock := c.lock()
	def, identity, ok := in.liveDefinition(profileID)
	if !ok {
		unlock()
		return
	}
	started := c.claimFailed(in, def, identity, true)
	unlock()
	c.launchClaims(started)
}

func (c *ProfileCatalog) claimFailed(in *inner, def definition, identity string, sessionObserved bool) []startedAttempt {
	var started []startedAttempt
	for _, key := range sortedCacheKeys(in.entries) {
		if key.identity != identity || in.entries[key].kind != entryFailed {
			continue
		}
		var attempt *probeAttempt
		if in.waitingForLogin(key) {
			// A session can supply only one model. Never fall through a
			// cache miss to a worker with the same rejected login.
			if !sessionObserved {
				continue
			}
			profile := def.config.Profiles[def.id]
			choices, ok := loadChoices(def.id, key.modelOption(), fingerprint(&profile))
			if !ok || !IsCurrent(&choices) {
				continue
			}
			attempt = newProbeAttempt(func() (probeOutcome, *attemptError) {
				return probeOutcome{choices: choices}, nil
			})
		} else {
			attempt = c.attempt(&def, key.modelOption())
		}
		in.entries[key] = entry{kind: entryPending, attempt: attempt}
		started = append(started, startedAttempt{key: key, attempt: attempt})
	}
	if len(started) > 0 {
		in.publication = nil
	}
	return started
}

// Recheck probes a live profile's default entry again, bypassing the
// process cache, after a session launched from it was refused a startup
// setting it offered: a provider can retire a model or a plan change can
// remove one without any change the expiry or the home watch sees. The
// default entry is the one placement reads offered models from. Like the
// expiry refresh, readers keep the entry until its probe succeeds.
//
// A refusal is answered only by a probe claimed after it. A refresh already
// running may have read the provider before the refusal, so it owes one
// more (refreshOwner.again), which any number of rechecks during it share.
func (c *ProfileCatalog) Recheck(profileID string) {
	in, unlock := c.lock()
	_, identity, ok := in.liveDefinition(profileID)
	if !ok {
		unlock()
		return
	}
	key := newCacheKey(identity, nil)
	launches := c.claimRefreshes(in, func(other cacheKey, _ *core.ProfileConfig) bool { return other == key }, false)
	if owner, refreshing := in.refreshing[key]; refreshing && len(launches) == 0 {
		owner.again = true
	}
	unlock()
	c.launchRefreshes(launches)
}

// liveDefinition is the live definition of profileID and its capabilities
// identity; false when the live configuration has no such profile or its
// definition is retired. Call with the catalog's lock held.
func (in *inner) liveDefinition(profileID string) (definition, string, bool) {
	if in.live == nil {
		return definition{}, "", false
	}
	profile, err := in.live.NamedProfile(profileID)
	if err != nil {
		return definition{}, "", false
	}
	identity := profile.CapabilitiesKey(profileID)
	def, ok := in.definitions[identity]
	if !ok || def.cancellation.Err() != nil {
		return definition{}, "", false
	}
	return def, identity, true
}

// claimModels claims an entry for the current model and each selected model
// choices lists that has none. The current model's efforts are already
// known; a selected model is probed. Every probe launches the harness, and
// aggregating harnesses such as OpenCode advertise hundreds of models, so a
// model nobody selected is probed only when a reader asks for it.
// homeDigest is what the probe that produced choices staged from; the
// copied current-model entry serves exactly that, so it settles at the same
// digest. Call with the catalog's lock held.
func (c *ProfileCatalog) claimModels(in *inner, def *definition, identity string, choices *core.ProfileConfig, homeDigest *[32]byte) []startedAttempt {
	var started []startedAttempt
	for _, model := range choices.Models {
		value := model.Value
		modelKey := newCacheKey(identity, &value)
		current := choices.Model != nil && *choices.Model == value
		selected := false
		for wanted := range in.wanted[identity] {
			if offer, ok := core.ModelCatalogResolve(choices.Models, wanted); ok && offer.Value == value {
				selected = true
				break
			}
		}
		if _, exists := in.entries[modelKey]; exists || !(current || selected) {
			continue
		}
		in.publication = nil
		if current {
			// A copy of stale choices shares their failed refresh.
			if from := newCacheKey(identity, nil); in.waitingForLogin(from) {
				in.failures[modelKey] = in.failures[from]
			}
			in.entries[modelKey] = entry{kind: entryReady, choices: cloneChoices(*choices)}
			if homeDigest != nil {
				in.homeSettled[modelKey] = *homeDigest
			}
		} else {
			pending := c.attempt(def, &value)
			in.entries[modelKey] = entry{kind: entryPending, attempt: pending}
			started = append(started, startedAttempt{key: modelKey, attempt: pending})
		}
	}
	return started
}

func (in *inner) expired(key cacheKey, choices *core.ProfileConfig) bool {
	return !in.waitingForLogin(key) && !IsCurrent(choices)
}

// startRefreshing checks ready entries against the choice lifetime until
// shutdown.
func (c *ProfileCatalog) startRefreshing() {
	go func() {
		// Startup discovery is already current; the first check waits.
		ticker := time.NewTicker(refreshCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-c.cancellation.Done():
				return
			case <-ticker.C:
			}
			c.refresh(c.inner.expired)
		}
	}()
}

// startWatchingHomes watches every distinct profile home for catalog-input
// edits until shutdown. The watch is the only code that stats or reads home
// files, and it runs here, never on a read path.
func (c *ProfileCatalog) startWatchingHomes() {
	go func() {
		// Startup discovery already reads the homes; the first pass only
		// baselines them.
		ticker := time.NewTicker(homeWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-c.cancellation.Done():
				return
			case <-ticker.C:
			}
			c.watchHomes()
		}
	}()
}

// watchHomes is one pass over every distinct profile home. For each
// profile, compare the digest its served answer was probed from — recorded
// when its last probe succeeded — against the digest of the home's files
// now. A mismatch means the home was edited after that probe read it (or no
// probe has succeeded yet), so re-probe exactly that profile through the
// keep-serving-the-old-answer refresh path. An edit therefore stays pending
// until a probe that read the edited home published: one that read it
// earlier records the old digest, and one that fails records nothing.
func (c *ProfileCatalog) watchHomes() {
	in, unlock := c.lock()
	identitiesByHome := map[homeKey]map[string]bool{}
	for identity, def := range in.definitions {
		// Only adopted profiles own automatic home checks. A draft may
		// share an enabled profile's ID while selecting another overlay.
		if def.cancellation.Err() != nil || !def.watching {
			continue
		}
		key, err := definitionHomeKey(&def)
		if err != nil {
			continue
		}
		if identitiesByHome[key] == nil {
			identitiesByHome[key] = map[string]bool{}
		}
		identitiesByHome[key][identity] = true
	}
	stats := maps.Clone(in.homeStats)
	settled := maps.Clone(in.homeSettled)
	parked := map[cacheKey]*failureEpisode{}
	served := []cacheKey{}
	for _, key := range sortedCacheKeys(in.entries) {
		if in.entries[key].kind == entryReady {
			served = append(served, key)
			// For a parked refresh, compare against the home that rejected
			// the login, even when the answer comes from an older home.
			if in.waitingForLogin(key) {
				parked[key] = in.failures[key]
				if digest := parked[key].homeDigest; digest != nil {
					settled[key] = *digest
				}
			}
		}
	}
	observedFailures := in.retryableFailures()
	unlock()

	type polledHome struct {
		files homeFiles
		ok    bool
	}
	polled := map[homeKey]polledHome{}
	for home := range identitiesByHome {
		var previous *homeFiles
		if files, ok := stats[home]; ok {
			previous = &files
		}
		files, ok := pollHomeFiles(home, previous)
		polled[home] = polledHome{files: files, ok: ok}
	}
	stale := map[string]bool{}
	converged := map[string]bool{}
	digestByIdentity := map[string][32]byte{}
	updates := map[homeKey]homeFiles{}
	for home, result := range polled {
		if !result.ok {
			// A hard read error keeps the previous stats, so the next pass
			// compares against the same knowledge.
			continue
		}
		current := result.files
		// A probe reads the whole home; the poll may reuse a hash taken
		// before a timestamp-preserving rewrite (cp -p) hid an edit from the
		// stat. When the poll saw no change yet a settled digest, or the
		// digest a retryable failure read, disagrees, the poll is behind:
		// re-hash in full so the identity converges instead of churning a
		// re-probe every pass.
		previous, hadPrevious := stats[home]
		pollBlind := hadPrevious && previous.digest == current.digest && func() bool {
			for identity := range identitiesByHome[home] {
				for _, key := range served {
					if digest, ok := settled[key]; key.identity == identity && ok && digest != current.digest {
						return true
					}
				}
				for _, failure := range observedFailures {
					if failure.key.identity == identity && failure.digest != nil && *failure.digest != current.digest {
						return true
					}
				}
			}
			return false
		}()
		if pollBlind {
			if fresh, ok := pollHomeFiles(home, nil); ok {
				current = fresh
			}
		}
		// The stat cache is only a polling optimization; store whatever the
		// pass observed.
		updates[home] = current
		// Every served answer must have been read from the home as it now
		// is. A Failed or Pending entry serves no complete answer — its own
		// supervisor finishes it, and its success records a digest that
		// joins the check — so it neither settles nor blocks convergence.
		for identity := range identitiesByHome[home] {
			everyEntrySettled := true
			for _, key := range served {
				if key.identity != identity {
					continue
				}
				if digest, ok := settled[key]; !ok || digest != current.digest {
					everyEntrySettled = false
					break
				}
			}
			if everyEntrySettled {
				converged[identity] = true
			} else {
				stale[identity] = true
			}
			digestByIdentity[identity] = current.digest
		}
	}
	// A failed re-probe records nothing, so the identity stays stale and the
	// next pass tries again; bound how often the re-probe repeats, matching
	// the expiry refresh cadence for persistent failures. Only failures arm
	// the window, against the digest they were correcting: a pass whose
	// current digest differs from the armed one is a fresh edit and
	// bypasses it. An identity observed converged this pass has nothing left
	// to retry: its window is cleared before deciding what launches, so a
	// follow-up edit after a success re-probes on the next pass instead of
	// waiting it out.
	watched := map[string]bool{}
	for _, identities := range identitiesByHome {
		for identity := range identities {
			watched[identity] = true
		}
	}
	now := time.Now()
	due := map[string]bool{}
	in, unlock = c.lock()
	for identity := range in.homeEditRetryAfter {
		if !watched[identity] || converged[identity] {
			delete(in.homeEditRetryAfter, identity)
		}
	}
	for identity := range stale {
		current := digestByIdentity[identity]
		retry, ok := in.homeEditRetryAfter[identity]
		if ok && retry.after.After(now) && (retry.armed == nil || *retry.armed == current) {
			continue
		}
		due[identity] = true
	}
	var started []*refreshOwner
	if len(due) > 0 {
		// A stale sibling cannot wake an unchanged rejected login, and
		// this observation cannot replace a newer rejection.
		started = c.claimRefreshes(in, func(key cacheKey, _ *core.ProfileConfig) bool {
			if !due[key.identity] {
				return false
			}
			if rejection := parked[key]; rejection != nil {
				return rejection == in.failures[key] && (rejection.homeDigest == nil || *rejection.homeDigest != digestByIdentity[key.identity])
			}
			return !in.waitingForLogin(key)
		}, false)
	}
	unlock()
	c.launchRefreshes(started)
	// A Failed entry serves no answer, so the pass above cannot see it go
	// stale. One whose attempt read an older home than the edit just
	// observed is replaced now. An unchanged home leaves it waiting for
	// its backoff or a change of login.
	c.reprobeEditedFailures(observedFailures, digestByIdentity)
	in, unlock = c.lock()
	defer unlock()
	for home, files := range updates {
		in.homeStats[home] = files
	}
	// Homes no profile uses anymore stop being watched, and identities no
	// definition serves stop being settled or throttled.
	for home := range in.homeStats {
		if _, ok := identitiesByHome[home]; !ok {
			delete(in.homeStats, home)
		}
	}
	for key := range in.homeSettled {
		if !watched[key.identity] {
			delete(in.homeSettled, key)
		}
	}
}

// reprobeEditedFailures replaces every observed Failed entry whose attempt
// read a home other than the one current records for its identity with a
// fresh probe, bypassing the owner's backoff: the person fixed what failed.
// Only the home watch calls this for live, enabled profiles. A
// re-probe that fails again records the digest it read, so an unchanged home
// waits for backoff or a change of login. Returns whether any started.
//
// current was read from the home after observed was taken from the entries.
// An entry replaced since, by a probe that read a newer home, no longer owns
// its observed attempt and is left to its own digest.
func (c *ProfileCatalog) reprobeEditedFailures(observed []failedAttempt, current map[string][32]byte) bool {
	var started []startedAttempt
	in, unlock := c.lock()
	var keys []cacheKey
	for _, failure := range observed {
		e, ok := in.entries[failure.key]
		if !ok || !e.owns(failure.attempt) {
			continue
		}
		digest, known := current[failure.key.identity]
		if e.kind == entryFailed && known && (failure.digest == nil || *failure.digest != digest) {
			keys = append(keys, failure.key)
		}
	}
	for _, key := range keys {
		def, ok := in.definitions[key.identity]
		if !ok || def.cancellation.Err() != nil || !in.probesAutomatically(&def) {
			continue
		}
		started = append(started, c.claimReprobe(in, &def, key))
	}
	unlock()
	c.launchClaims(started)
	return len(started) > 0
}

// editRetryWait is how long after a failed edit re-probe the home watch
// tries again (Rust: the `home_edit_retry_wait` method).
func (c *ProfileCatalog) editRetryWait() time.Duration {
	return c.homeEditRetryWait
}

// refresh probes again every ready entry that expired selects under
// the catalog lock. Readers keep
// the entry until a probe succeeds; a failed probe leaves it in place and
// records nothing. Returns the keys whose probes launched.
func (c *ProfileCatalog) refresh(expired func(key cacheKey, choices *core.ProfileConfig) bool) []cacheKey {
	in, unlock := c.lock()
	started := c.claimRefreshes(in, expired, false)
	unlock()
	launched := make([]cacheKey, len(started))
	for index, owner := range started {
		launched[index] = owner.key
	}
	c.launchRefreshes(started)
	return launched
}

// refreshOwner owns the refresh of a ready entry from its claim until it
// retires, under the catalog's lock.
type refreshOwner struct {
	key          cacheKey
	attempt      *probeAttempt
	cancellation context.Context
	// again: a recheck arrived while this refresh ran, so one more refresh
	// of the entry follows it, whatever its outcome (Recheck).
	again bool
}

// claimRefreshes claims a refresh for every ready entry that expired selects
// and no live refresh owns. A retired definition's owner never publishes,
// so it is replaced rather than left to absorb a recheck. Call with the
// catalog's lock held, then launchRefreshes once it is released.
func (c *ProfileCatalog) claimRefreshes(in *inner, expired func(key cacheKey, choices *core.ProfileConfig) bool, includeDisabled bool) []*refreshOwner {
	var started []*refreshOwner
	keys := []cacheKey{}
	for _, key := range sortedCacheKeys(in.entries) {
		e := in.entries[key]
		owner, refreshing := in.refreshing[key]
		if e.kind == entryReady && expired(key, &e.choices) && (!refreshing || owner.cancellation.Err() != nil) {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		def, ok := in.definitions[key.identity]
		if !ok || def.cancellation.Err() != nil {
			continue
		}
		if !includeDisabled && !in.probesAutomatically(&def) {
			continue
		}
		started = append(started, c.claimRefresh(in, key, &def))
	}
	return started
}

func (c *ProfileCatalog) claimRefresh(in *inner, key cacheKey, def *definition) *refreshOwner {
	owner := &refreshOwner{key: key, attempt: c.attemptRefresh(def, key.modelOption()), cancellation: def.cancellation}
	in.refreshing[key] = owner
	return owner
}

func (c *ProfileCatalog) launchRefreshes(started []*refreshOwner) {
	for _, owner := range started {
		go c.driveRefresh(owner)
	}
}

// claimAgain claims the refresh a retired owner owes the rechecks that
// arrived while it ran. Call with the catalog's lock held, after the owner
// left in.refreshing.
func (c *ProfileCatalog) claimAgain(in *inner, owner *refreshOwner) []*refreshOwner {
	if !owner.again {
		return nil
	}
	return c.claimRefreshes(in, func(key cacheKey, _ *core.ProfileConfig) bool { return key == owner.key }, false)
}

func (c *ProfileCatalog) driveRefresh(owner *refreshOwner) {
	key, attempt := owner.key, owner.attempt
	completed := false
	select {
	case <-owner.cancellation.Done():
	case <-attempt.start():
		completed = true
	}
	in, unlock := c.edit()
	if current, ok := in.refreshing[key]; !ok || current != owner {
		unlock()
		return
	}
	delete(in.refreshing, key)
	// A retired definition's refresh owes nothing: its successor reads anew.
	if !completed || owner.cancellation.Err() != nil {
		unlock()
		return
	}
	c.reportProbeResult(in, key, attempt.outcome, attempt.err)
	if failure := attempt.err; failure != nil {
		// The re-probe failed: the entry keeps its pre-edit copy and the
		// identity stays stale. Re-arm the retry window so the next pass
		// waits it out instead of re-probing the identity every poll. The
		// window retries one digest — the home state the failed probe read,
		// else the state the entry serves — so a pass whose current digest
		// differs is a fresh edit and bypasses it, even for an entry a
		// cache-served publish never settled. With no digest known at all,
		// the window stays unarmed: any current digest could be a fresh
		// edit's, and the window must not suppress it. The window is cleared
		// by the home watch when it observes every served entry settled,
		// never by a probe.
		armed := failure.episode.homeDigest
		if armed == nil {
			armed = in.settledDigest(key)
		}
		if retry, ok := in.homeEditRetryAfter[key.identity]; ok {
			retry.after = time.Now().Add(c.editRetryWait())
			// Adopt the digest this failure read: the window retries the
			// state the probe just failed, so an unchanged home waits the
			// bound instead of re-probing every pass. A newer edit still
			// bypasses, differing from the armed digest.
			if armed != nil {
				retry.armed = armed
			}
			in.homeEditRetryAfter[key.identity] = retry
		} else if armed != nil {
			// Arm only when some digest is known: with none, any current
			// digest could be a fresh edit's, and the window must not
			// suppress it.
			in.homeEditRetryAfter[key.identity] = homeEditRetry{after: time.Now().Add(c.editRetryWait()), armed: armed}
		}
		again := c.claimAgain(in, owner)
		unlock()
		c.launchRefreshes(again)
		return
	}
	outcome := attempt.outcome
	previousEntry, ok := in.entries[key]
	if !ok || previousEntry.kind != entryReady {
		unlock()
		return
	}
	previous := previousEntry.choices
	digest := outcome.homeDigest
	if digest != nil {
		in.homeSettled[key] = *digest
	}
	// Discharge the failed-reprobe window only when this success leaves the
	// identity at one digest: a still-failing sibling keeps its older digest
	// and the window's bound, whatever order the probes complete in. The
	// home watch also clears the window for identities it observes
	// converged.
	if in.convergedAtOneDigest(key.identity) {
		delete(in.homeEditRetryAfter, key.identity)
	}
	choices := cloneChoices(outcome.choices)
	in.entries[key] = entry{kind: entryReady, choices: choices}
	var started []startedAttempt
	if !key.hasModel {
		def := in.definitions[key.identity]
		started = c.claimModels(in, &def, key.identity, &choices, digest)
	}
	again := c.claimAgain(in, owner)
	previous.ObservedAt = choices.ObservedAt
	changed := len(started) > 0 || !profileConfigsEqual(&previous, &choices)
	unlock()
	if changed {
		c.publish()
	}
	for _, claimed := range started {
		c.spawn(claimed.key, claimed.attempt)
	}
	c.launchRefreshes(again)
}

func (c *ProfileCatalog) attempt(def *definition, model *string) *probeAttempt {
	return c.buildAttempt(def, model, false)
}

// attemptRefresh is a re-probe the owner launches after detecting a change
// the cache cannot see, such as an edited home: the harness must answer
// from the current files, so the process-global cache is bypassed. Readers
// that join a pending first probe keep the plain attempt above.
func (c *ProfileCatalog) attemptRefresh(def *definition, model *string) *probeAttempt {
	return c.buildAttempt(def, model, true)
}

// probeInputs records what a probe started with. Changes while it runs
// must remain visible to the home and credential watchers.
type probeInputs struct {
	homeDigest *[32]byte
	login      accounts.CredentialObservation
}

func (c *ProfileCatalog) buildAttempt(def *definition, model *string, refresh bool) *probeAttempt {
	id := def.id
	config := def.config
	cancellation := def.cancellation
	var selected *string
	if model != nil {
		value := *model
		selected = &value
	}
	capture := func() probeInputs {
		inputs := probeInputs{homeDigest: definitionHomeDigest(def)}
		profile := config.Profiles[id]
		login, err := c.readCredentials(cancellation, id, &profile)
		if err != nil {
			// A later successful read can wake even a missing login.
			login.Credentials = "unreadable"
		}
		inputs.login = login
		return inputs
	}
	var probe func() (Discovery, error)
	if c.probe != nil {
		// As in Rust, the probe is called now and its work runs when the
		// attempt first runs.
		var run ProbeRun
		if selected == nil {
			run = c.probe.probe(id)
		} else {
			run = c.probe.modelProbe(id, *selected)
		}
		probe = func() (Discovery, error) {
			inputs := capture()
			choices, err := run(cancellation)
			return Discovery{Choices: choices, Probed: err == nil, inputs: inputs}, err
		}
	} else {
		probe = func() (Discovery, error) {
			return serializedUntil(context.Background(), id, cancellation, func(cancelled *atomic.Bool) (Discovery, error) {
				return discoverWithProvenance(config, id, selected, refresh, cancelled, capture)
			})
		}
	}
	return newProbeAttempt(func() (probeOutcome, *attemptError) {
		discovery, err := probe()
		inputs := discovery.inputs
		if err != nil {
			return probeOutcome{}, newAttemptError(err, inputs.homeDigest, inputs.login)
		}
		// Only successful probes settle the home. Stale choices predate
		// the failed probe whose inputs we keep for the next check.
		outcome := probeOutcome{choices: discovery.Choices, probed: discovery.Probed}
		if discovery.Probed {
			outcome.homeDigest = inputs.homeDigest
		}
		if discovery.Failure != nil {
			outcome.failure = newAttemptError(discovery.Failure, inputs.homeDigest, inputs.login)
		}
		return outcome, nil
	})
}

func (c *ProfileCatalog) spawn(key cacheKey, attempt *probeAttempt) {
	go c.drive(key, attempt)
}

// drive supervises the entry at key while attempt owns it: it publishes the
// attempt's result and retries a retryable failure with backoff until the
// entry is replaced or its definition retired.
func (c *ProfileCatalog) drive(key cacheKey, attempt *probeAttempt) {
	in, unlock := c.lock()
	if e, ok := in.entries[key]; !ok || !e.owns(attempt) {
		unlock()
		return
	}
	cancellation := in.definitions[key.identity].cancellation
	unlock()
	failures := 0
	for {
		select {
		case <-cancellation.Done():
			return
		case <-attempt.start():
		}
		outcome, failure := attempt.outcome, attempt.err
		var started []startedAttempt
		delay := retryDelays[min(failures, len(retryDelays)-1)]
		in, unlock := c.edit()
		if e, ok := in.entries[key]; !ok || !e.owns(attempt) || cancellation.Err() != nil {
			unlock()
			return
		}
		c.reportProbeResult(in, key, outcome, failure)
		if failure == nil {
			if outcome.homeDigest != nil {
				in.homeSettled[key] = *outcome.homeDigest
			}
			// See driveRefresh: discharge the window only at one digest, so
			// a failing sibling keeps the bound.
			if in.convergedAtOneDigest(key.identity) {
				delete(in.homeEditRetryAfter, key.identity)
			}
			choices := cloneChoices(outcome.choices)
			in.entries[key] = entry{kind: entryReady, choices: choices}
			if !key.hasModel {
				def := in.definitions[key.identity]
				started = append(started, c.claimModels(in, &def, key.identity, &choices, outcome.homeDigest)...)
			}
		} else {
			// The same delay the owner sleeps below, so a reader can say when
			// the next attempt is due.
			var retryAt *time.Time
			if def := in.definitions[key.identity]; failure.episode.retriesOnTimer() && in.probesAutomatically(&def) {
				due := time.Now().Add(delay)
				retryAt = &due
			}
			in.entries[key] = entry{
				kind:    entryFailed,
				attempt: attempt,
				retryAt: retryAt,
			}
		}
		unlock()
		c.publish()
		for _, claimed := range started {
			c.spawn(claimed.key, claimed.attempt)
		}
		// Credential changes and new definitions claim their own attempts.
		if failure == nil || !failure.episode.retriesOnTimer() {
			return
		}
		failures++
		timer := time.NewTimer(delay)
		select {
		case <-cancellation.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		in, unlock = c.edit()
		if e, ok := in.entries[key]; !ok || !e.owns(attempt) {
			unlock()
			return
		}
		// A disabled profile is probed only on request: the failure stays,
		// and the next request that names the profile starts one fresh
		// attempt (RereadFailed).
		def := in.definitions[key.identity]
		if !in.probesAutomatically(&def) {
			unlock()
			return
		}
		attempt = c.attempt(&def, key.modelOption())
		in.entries[key] = entry{kind: entryPending, attempt: attempt}
		unlock()
		c.publish()
	}
}

// fetch is what id offers under its `models` allow-list. Every reader of a
// profile's choices comes through here or through Snapshot.
func (c *ProfileCatalog) fetch(ctx context.Context, config *core.Config, id string, model *string) (core.ProfileConfig, error) {
	profile, err := config.NamedProfile(id)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	identity := profile.CapabilitiesKey(id)
	// Model-specific probes select that model to discover its efforts. Only
	// the default probe can grant the default-model exemption.
	specific := model != nil
	choices, err := c.fetchUnrestricted(ctx, config, id, model)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	allowed := c.currentModelOffer(identity)
	if allowed.IsUnrestricted() {
		return choices, nil
	}
	selected := choices.Model
	// A default read already carries the default model. A model-specific
	// read uses the default entry it already depended on. Reading it must
	// not start another live probe and replace concurrent readers.
	var defaultModel *string
	if specific {
		in, unlock := c.lock()
		cached, ok := in.entries[newCacheKey(identity, nil)]
		unlock()
		switch {
		case !ok:
			fetched, err := c.fetchUnrestricted(ctx, config, id, nil)
			if err != nil {
				return core.ProfileConfig{}, err
			}
			defaultModel = fetched.Model
		case cached.kind == entryReady:
			defaultModel = cached.choices.Model
		case cached.kind == entryPending:
			outcome, failure, ok := cached.attempt.wait(ctx)
			if !ok {
				return core.ProfileConfig{}, ctx.Err()
			}
			if failure != nil {
				return core.ProfileConfig{}, failure.forReader(failure.reason)
			}
			defaultModel = outcome.choices.Model
		default:
			return core.ProfileConfig{}, cached.failedEntryError(true)
		}
	} else {
		defaultModel = selected
	}
	choices.Model = defaultModel
	// The list may have changed during the probes; apply the current one.
	allowed = c.currentModelOffer(identity)
	choices = choices.RestrictedTo(&allowed)
	choices.Model = selected
	return choices, nil
}

// currentModelOffer is the model offer of identity under the catalog's
// lock.
func (c *ProfileCatalog) currentModelOffer(identity string) core.ModelOffer {
	in, unlock := c.lock()
	defer unlock()
	return in.modelOffer(identity)
}

// fetchUnrestricted is what id's harness advertises, before the allow-list.
// Only `mj doctor` asks for this, to compare the allow-list with the
// catalogue.
func (c *ProfileCatalog) fetchUnrestricted(ctx context.Context, config *core.Config, id string, model *string) (core.ProfileConfig, error) {
	return c.fetchSettled(ctx, config, id, model)
}

// fetchSettled: admission checks configured choices against the warm owner.
func (c *ProfileCatalog) fetchSettled(ctx context.Context, config *core.Config, id string, model *string) (core.ProfileConfig, error) {
	return c.fetchSettledFor(ctx, config, id, model, false)
}

var errRetired = errors.New("profile definition retired")

// IsStaleConfiguration reports a disagreement with the adopted profile identity.
func IsStaleConfiguration(err error) bool {
	return errors.Is(err, errRetired)
}

func retiredProfile(id string) error {
	return core.RefusalPreconditionf("Profile %s changed while this request was running. Try again.", id).Wrap(errRetired)
}

// A draft preview can share the probe but cannot authorize a live read.
func (in *inner) readSource(config *core.Config, id, identity string, draft bool) *core.Config {
	if draft || in.live == nil {
		return config
	}
	live, err := in.live.NamedProfile(id)
	if err != nil || live.CapabilitiesKey(id) != identity {
		return nil
	}
	return in.live
}

func (c *ProfileCatalog) fetchSettledFor(ctx context.Context, config *core.Config, id string, model *string, draft bool) (core.ProfileConfig, error) {
	profile, err := config.NamedProfile(id)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	identity := profile.CapabilitiesKey(id)
	// Claim and reuse under the same lock, so concurrent first readers
	// cannot replace each other's owner. Only warm passes refresh it.
	in, unlock := c.lock()
	if c.cancellation.Err() != nil {
		unlock()
		return core.ProfileConfig{}, errors.New("profile discovery cancelled by daemon shutdown")
	}
	source := in.readSource(config, id, identity, draft)
	if source == nil {
		unlock()
		return core.ProfileConfig{}, retiredProfile(id)
	}
	var started []startedAttempt
	if def, ok := in.definitions[identity]; !ok || def.cancellation.Err() != nil {
		if source != in.live {
			owned := cloneConfig(source)
			source = &owned
		}
		started = c.claimDefinition(in, source, id, identity, !draft && source == in.live)
	}
	var refreshes []*refreshOwner
	if !source.Profiles[id].Enabled {
		// Disabled profiles have no background retries or refreshes.
		started = append(started, c.claimFailed(in, in.definitions[identity], identity, false)...)
		refreshes = c.claimRefreshes(in, func(key cacheKey, choices *core.ProfileConfig) bool {
			return key.identity == identity && in.expired(key, choices)
		}, true)
	}
	key := newCacheKey(identity, model)
	unlock()
	c.launchClaims(started)
	c.launchRefreshes(refreshes)
	revisions := c.subscribe()
	defer revisions.close()
	// The entry this call last waited on a probe for. A failure it waited for
	// is fresh; any other is a cached one, and says so.
	var waitedKey *cacheKey
	checkedLogin := false
	for {
		// Subscribe before inspecting ownership, so completion cannot be
		// missed. Readers never drive or publish the supervisor's attempt.
		in, unlock := c.lock()
		if c.cancellation.Err() != nil {
			unlock()
			return core.ProfileConfig{}, errors.New("profile discovery cancelled by daemon shutdown")
		}
		def, ok := in.definitions[key.identity]
		if in.readSource(config, id, identity, draft) == nil || !ok || def.cancellation.Err() != nil {
			unlock()
			return core.ProfileConfig{}, retiredProfile(id)
		}
		cancellation := def.cancellation
		defaultKey := newCacheKey(identity, nil)
		defaultEntry, ok := in.entries[defaultKey]
		if !ok {
			unlock()
			return core.ProfileConfig{}, errors.New("default claimed by ensure")
		}
		var current entry
		var started *probeAttempt
		readKey := key
		if existing, ok := in.entries[key]; key.hasModel && defaultEntry.kind != entryReady {
			current = defaultEntry
			readKey = defaultKey
		} else if ok {
			current = existing
		} else {
			attempt := c.attempt(&def, key.modelOption())
			current = entry{kind: entryPending, attempt: attempt}
			in.publication = nil
			in.entries[key] = current
			started = attempt
		}
		parked := in.waitingForLogin(readKey)
		cached := waitedKey == nil || *waitedKey != readKey
		checkReady := current.kind == entryReady && (parked || key.hasModel && in.waitingForLogin(defaultKey))
		waitForLogin := current.kind == entryFailed && cached && parked && !checkedLogin
		var pass *credentialCheck
		var start func()
		if checkReady || waitForLogin {
			if err := ctx.Err(); err != nil {
				unlock()
				return core.ProfileConfig{}, err
			}
			pass, start = c.requestCredentialCheck(in, identity, true)
		}
		unlock()
		if start != nil {
			go start()
		}
		if started != nil {
			c.spawn(key, started)
			c.publish()
		}
		switch current.kind {
		case entryReady:
			return cloneChoices(current.choices), nil
		case entryFailed:
			if !waitForLogin {
				return core.ProfileConfig{}, current.failedEntryError(cached)
			}
			checkedLogin = true
			select {
			case <-pass.done:
				if err := ctx.Err(); err != nil {
					return core.ProfileConfig{}, err
				}
			case <-ctx.Done():
				_, unlock := c.lock()
				pass.requests--
				unlock()
				return core.ProfileConfig{}, ctx.Err()
			case <-c.cancellation.Done():
				return core.ProfileConfig{}, errors.New("profile discovery cancelled by daemon shutdown")
			case <-cancellation.Done():
				// Rejoin a replacement definition, or report shutdown.
			}
			continue
		case entryPending:
			waited := readKey
			waitedKey = &waited
		}
		// Shutdown also cancels this definition; report the owning cause
		// consistently when both tokens are ready.
		select {
		case <-c.cancellation.Done():
			return core.ProfileConfig{}, errors.New("profile discovery cancelled by daemon shutdown")
		case <-cancellation.Done():
			// A warm pass can replace this identity while we wait. Rejoin
			// its current owner under the lock on the next iteration.
		case <-revisions.changed:
			revisions.caughtUp()
		case <-ctx.Done():
			return core.ProfileConfig{}, ctx.Err()
		}
	}
}

// failedEntryError is the error a reader returns for a failed entry. A
// failure served from the cache says so and how to get past it: the person
// fixes the profile, which the home watch picks up, or restarts the daemon,
// or waits for the owner's next attempt. The refusal, when the failure
// carries one, travels with it.
func (e entry) failedEntryError(servedFromCache bool) error {
	return e.attempt.err.forReader(e.failedReason(servedFromCache))
}

func (e entry) failedReason(servedFromCache bool) error {
	reason := e.attempt.err.reason
	if !servedFromCache || e.retryAt == nil {
		return reason
	}
	remaining := max(int64(time.Until(*e.retryAt)/time.Second), 1)
	words := l10n.Msg("%s (cached failure; fix the profile configuration, run `%s`, or retry in %ds)", reason, core.MjCommand("daemon restart"), remaining)
	refusal, ok := core.RefusalOf(reason)
	if !ok {
		return l10n.NewError("%s", words)
	}
	var kept core.Refusal
	switch refusal.Kind() {
	case core.RefusalKindPrecondition:
		kept = core.RefusalPreconditionMsg(words)
	case core.RefusalKindUnusable:
		kept = core.RefusalUnusableMsg(words)
	default:
		panic(fmt.Sprintf("unclassified refusal kind %d", refusal.Kind()))
	}
	if code, ok := refusal.Code(); ok {
		kept = kept.WithCode(code)
	}
	return kept
}

// Live is a copy of the adopted configuration.
func (c *ProfileCatalog) Live() (core.Config, error) {
	config, err := c.liveSnapshot()
	if err != nil {
		return core.Config{}, err
	}
	return cloneConfig(config), nil
}

func (c *ProfileCatalog) liveSnapshot() (*core.Config, error) {
	in, unlock := c.lock()
	defer unlock()
	if in.live == nil {
		return nil, errors.New("the profile catalogue has not adopted a configuration")
	}
	return in.live, nil
}

// cloneConfig is Rust's `Config::clone`: a copy that shares no map or slice
// a caller could mutate with the original. core.DeepClone copies every
// exported path; a profile's Environment keeps its tables in unexported
// fields, so it is cloned on its own.
func cloneConfig(config *core.Config) core.Config {
	clone := core.DeepClone(*config)
	for id, profile := range clone.Profiles {
		profile.Environment = config.Profiles[id].Environment.Clone()
		clone.Profiles[id] = profile
	}
	return clone
}

// configsEqual is Config's derived PartialEq: profiles compare as
// HarnessProfile.Equal does, everything else field by field. A present
// empty table and an absent one may compare unequal here, which only costs
// a redundant publication.
func configsEqual(a, b *core.Config) bool {
	if len(a.Profiles) != len(b.Profiles) {
		return false
	}
	for id, profile := range a.Profiles {
		other, ok := b.Profiles[id]
		if !ok || !profile.Equal(other) {
			return false
		}
	}
	left, right := *a, *b
	left.Profiles, right.Profiles = nil, nil
	return reflect.DeepEqual(left, right)
}

// modelOffersEqual is ModelOffer's derived PartialEq.
func modelOffersEqual(a, b core.ModelOffer) bool {
	return slices.Equal(a.Models, b.Models) && slices.Equal(a.ExcludedScopes, b.ExcludedScopes)
}

// modelOffersByProfileEqual compares every profile's model offer in a and b
// (Rust: the two `BTreeMap<String, ModelOffer>`).
func modelOffersByProfileEqual(a, b *core.Config) bool {
	if len(a.Profiles) != len(b.Profiles) {
		return false
	}
	for id, profile := range a.Profiles {
		other, ok := b.Profiles[id]
		if !ok || !modelOffersEqual(profile.ModelOffer(), other.ModelOffer()) {
			return false
		}
	}
	return true
}

// profileConfigsEqual is ProfileConfig's derived PartialEq.
func profileConfigsEqual(a, b *core.ProfileConfig) bool {
	if (a.Model == nil) != (b.Model == nil) || (a.Model != nil && *a.Model != *b.Model) {
		return false
	}
	return a.ObservedAt == b.ObservedAt &&
		slices.EqualFunc(a.Models, b.Models, sessionConfigChoicesEqual) &&
		slices.EqualFunc(a.Efforts, b.Efforts, sessionConfigChoicesEqual)
}

// sessionConfigChoicesEqual is SessionConfigChoice's derived PartialEq.
func sessionConfigChoicesEqual(a, b core.SessionConfigChoice) bool {
	if a.Value != b.Value || a.Name != b.Name {
		return false
	}
	if a.Description == nil || b.Description == nil {
		return a.Description == b.Description
	}
	return *a.Description == *b.Description
}

// ModelOffer is the live model offer of profile id.
func (c *ProfileCatalog) ModelOffer(id string) core.ModelOffer {
	in, unlock := c.lock()
	defer unlock()
	if in.live == nil {
		return core.ModelOffer{}
	}
	profile, err := in.live.NamedProfile(id)
	if err != nil {
		return core.ModelOffer{}
	}
	return profile.ModelOffer()
}

// CachedModelEfforts is the efforts profile id offers for model when a
// completed discovery of that model, or of the default model it is, already
// holds them, including a confirmed empty list; false is unknown. Never
// starts a probe.
func (c *ProfileCatalog) CachedModelEfforts(id string, model string) ([]core.SessionConfigChoice, bool) {
	in, unlock := c.lock()
	defer unlock()
	if in.live == nil {
		return nil, false
	}
	profile, err := in.live.NamedProfile(id)
	if err != nil {
		return nil, false
	}
	identity := profile.CapabilitiesKey(id)
	// The default entry and the default model's own entry refresh
	// independently; the newer observation answers. Either entry counts only
	// when it reports the requested model: a model-specific probe can answer
	// with the harness's default instead.
	var newest *core.ProfileConfig
	for _, key := range []cacheKey{newCacheKey(identity, nil), newCacheKey(identity, &model)} {
		e, ok := in.entries[key]
		if !ok || e.kind != entryReady || e.choices.Model == nil || *e.choices.Model != model {
			continue
		}
		// Rust's max_by_key keeps the last of equal maxima.
		if newest == nil || e.choices.ObservedAt >= newest.ObservedAt {
			choices := e.choices
			newest = &choices
		}
	}
	if newest == nil {
		return nil, false
	}
	return nonNilChoices(slices.Clone(newest.Efforts)), true
}

func (c *ProfileCatalog) Candidates() ([]ProfileCandidate, error) {
	config, err := c.Live()
	if err != nil {
		return nil, err
	}
	candidates := []ProfileCandidate{}
	for id, profile := range config.EnabledProfiles() {
		candidates = append(candidates, ProfileCandidate{ID: id, Kind: profile.Kind})
	}
	return candidates, nil
}

func (c *ProfileCatalog) ReadyCandidates(model string) ([]ProfileCandidate, error) {
	config, err := c.Live()
	if err != nil {
		return nil, err
	}
	snapshot := c.Snapshot()
	published := snapshot.Get()
	identity := core.DaemonCapabilitiesView(published, &config).ModelID(nil, model)
	candidates := []ProfileCandidate{}
	for id, profile := range config.EnabledProfiles() {
		capabilities, ok := published.Profiles[profile.CapabilitiesKey(id)]
		if !ok || capabilities.Choices.Kind != core.CapabilityStateReady {
			continue
		}
		if model != "" {
			if _, offered := core.Offer(capabilities.Choices.Value.Models, identity, model); !offered {
				continue
			}
		}
		candidates = append(candidates, ProfileCandidate{ID: id, Kind: profile.Kind})
	}
	return candidates, nil
}

func (c *ProfileCatalog) ConfiguredCandidates() ([]ProfileCandidate, error) {
	config, err := c.Live()
	if err != nil {
		return nil, err
	}
	return ConfiguredCandidates(&config), nil
}
func ConfiguredCandidates(config *core.Config) []ProfileCandidate {
	candidates := []ProfileCandidate{}
	for id, profile := range config.EnabledProfiles() {
		candidates = append(candidates, ProfileCandidate{ID: id, Kind: profile.Kind})
	}
	return candidates
}

func (c *ProfileCatalog) ModelCapabilities(ctx context.Context, profile string, model string) (core.ProfileConfig, error) {
	return c.liveCapabilities(ctx, profile, &model)
}

// UnrestrictedCapabilities is the catalogue id's harness advertises,
// ignoring its `models` allow-list. See fetchUnrestricted.
func (c *ProfileCatalog) UnrestrictedCapabilities(ctx context.Context, id string) (core.ProfileConfig, error) {
	return c.readLive(ctx, id, nil, true)
}

func (c *ProfileCatalog) liveCapabilities(ctx context.Context, id string, model *string) (core.ProfileConfig, error) {
	return c.readLive(ctx, id, model, false)
}

func (c *ProfileCatalog) readLive(ctx context.Context, id string, model *string, unrestricted bool) (core.ProfileConfig, error) {
	for {
		config, err := c.liveSnapshot()
		if err != nil {
			return core.ProfileConfig{}, err
		}
		profile, err := config.NamedProfile(id)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		identity := profile.CapabilitiesKey(id)
		var choices core.ProfileConfig
		if unrestricted {
			choices, err = c.fetchUnrestricted(ctx, config, id, model)
		} else {
			choices, err = c.fetch(ctx, config, id, model)
		}
		current, liveErr := c.liveSnapshot()
		if liveErr != nil {
			return core.ProfileConfig{}, liveErr
		}
		if current == config {
			return choices, err
		}
		if profile, nameErr := current.NamedProfile(id); !IsStaleConfiguration(err) && nameErr == nil && profile.CapabilitiesKey(id) == identity {
			return choices, err
		}
		// Only this profile's configured definition changed. Follow its new
		// owner; unrelated profile updates cannot retire this read.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return core.ProfileConfig{}, ctxErr
		}
	}
}

// Capabilities reads every profile in profiles concurrently, in order; the
// first failure in that order is the error.
func (c *ProfileCatalog) Capabilities(ctx context.Context, profiles []string) ([]core.ProfileConfig, error) {
	if _, err := c.Live(); err != nil {
		return nil, err
	}
	type read struct {
		choices core.ProfileConfig
		err     error
	}
	reads := make([]read, len(profiles))
	var waiting sync.WaitGroup
	for index, id := range profiles {
		waiting.Go(func() {
			choices, err := c.liveCapabilities(ctx, id, nil)
			reads[index] = read{choices: choices, err: err}
		})
	}
	waiting.Wait()
	capabilities := make([]core.ProfileConfig, 0, len(profiles))
	for _, read := range reads {
		if read.err != nil {
			return nil, read.err
		}
		capabilities = append(capabilities, read.choices)
	}
	return capabilities, nil
}

// AdmissionOptions reads each selection from the warm owners. Profiles for
// unrequested harnesses are filtered out before their default probes start.
func (c *ProfileCatalog) AdmissionOptions(ctx context.Context, config *core.Config, parent string, models map[ModelSelectionKey]bool) (map[ModelSelectionKey]core.SubagentOptions, error) {
	if _, err := config.NamedProfile(parent); err != nil {
		return nil, err
	}
	type read struct {
		choices core.ProfileConfig
		err     error
	}
	wildcard := false
	harnesses := map[core.HarnessKind]bool{}
	for selection := range models {
		if selection.Harness == "" {
			wildcard = true
		} else {
			harnesses[selection.Harness] = true
		}
	}
	ids := []string{}
	for id, profile := range config.EnabledProfiles() {
		if wildcard || harnesses[profile.Kind] {
			ids = append(ids, id)
		}
	}
	reads := make([]read, len(ids))
	var waiting sync.WaitGroup
	for index, id := range ids {
		waiting.Go(func() {
			choices, err := c.fetchSettled(ctx, config, id, nil)
			reads[index] = read{choices: choices, err: err}
		})
	}
	waiting.Wait()
	defaults := make(map[string]read, len(ids))
	for index, id := range ids {
		defaults[id] = reads[index]
	}
	sorted := slices.SortedFunc(maps.Keys(models), func(left, right ModelSelectionKey) int {
		return cmp.Or(cmp.Compare(left.Harness, right.Harness), cmp.Compare(left.Model, right.Model))
	})
	type admitted struct {
		options core.SubagentOptions
		err     error
	}
	results := make([]admitted, len(sorted))
	for index, selection := range sorted {
		waiting.Go(func() {
			options, err := SubagentOptionsWith(ctx, config, parent, selection,
				func(ctx context.Context, id string, selected *string) (core.ProfileConfig, error) {
					if selected == nil {
						result := defaults[id]
						if result.err != nil {
							return core.ProfileConfig{}, result.err
						}
						return cloneChoices(result.choices), nil
					}
					return c.fetchSettled(ctx, config, id, selected)
				})
			results[index] = admitted{options: options, err: err}
		})
	}
	waiting.Wait()
	options := make(map[ModelSelectionKey]core.SubagentOptions, len(sorted))
	for index, selection := range sorted {
		if results[index].err != nil {
			return nil, results[index].err
		}
		options[selection] = results[index].options
	}
	return options, nil
}

func (c *ProfileCatalog) OptionsFor(ctx context.Context, config *core.Config, parent string, selection ModelSelectionKey) (core.SubagentOptions, error) {
	return SubagentOptionsWith(ctx, config, parent, selection, func(ctx context.Context, id string, model *string) (core.ProfileConfig, error) {
		return c.fetch(ctx, config, id, model)
	})
}

// DraftOptionsFor lets Settings restore retired identities before warming.
// SubagentOptionsWith selects the profiles and applies the draft's model offers.
func (c *ProfileCatalog) DraftOptionsFor(ctx context.Context, config *core.Config, parent string, selection ModelSelectionKey) (core.SubagentOptions, error) {
	return SubagentOptionsWith(ctx, config, parent, selection, func(ctx context.Context, id string, model *string) (core.ProfileConfig, error) {
		return c.fetchSettledFor(ctx, config, id, model, true)
	})
}

// lock takes the catalog's lock (Rust: the MutexGuard); call unlock when
// done.
func (c *ProfileCatalog) lock() (in *inner, unlock func()) {
	c.mu.Lock()
	if c.inner.entries == nil {
		c.inner.definitions = map[string]definition{}
		c.inner.entries = map[cacheKey]entry{}
		c.inner.wanted = map[string]map[string]bool{}
		c.inner.refreshing = map[cacheKey]*refreshOwner{}
		c.inner.failures = map[cacheKey]*failureEpisode{}
		c.inner.homeStats = map[homeKey]homeFiles{}
		c.inner.homeSettled = map[cacheKey][32]byte{}
		c.inner.homeEditRetryAfter = map[string]homeEditRetry{}
	}
	return &c.inner, c.mu.Unlock
}

// edit is lock, discarding the cached publication first.
func (c *ProfileCatalog) edit() (in *inner, unlock func()) {
	in, unlock = c.lock()
	in.publication = nil
	return in, unlock
}

// BuildProfileCatalog is a catalog that answers from probe and modelProbe
// instead of discovery (Rust: `ProfileCatalog::build`, hidden from the
// docs).
func BuildProfileCatalog(cancellation context.Context, probe Probe, modelProbe ModelProbe) *ProfileCatalog {
	catalog := NewProfileCatalog(cancellation)
	catalog.probe = &catalogProbe{probe: probe, modelProbe: modelProbe}
	// A synthetic probe sees only the profile's environment.
	empty := func(context.Context) (map[string]string, error) { return nil, nil }
	catalog.readCredentials = func(ctx context.Context, id string, profile *core.HarnessProfile) (accounts.CredentialObservation, error) {
		return accounts.ProfileCredentialFingerprintWithEnv(ctx, id, profile, empty)
	}
	return catalog
}

// NewProfileCatalogWithProbe is a catalog whose default and model-specific
// probes are both probe (Rust: `ProfileCatalog::with_probe`, hidden from the
// docs).
func NewProfileCatalogWithProbe(probe Probe) *ProfileCatalog {
	return BuildProfileCatalog(context.Background(), probe, func(profile string, _ string) ProbeRun {
		return probe(profile)
	})
}

// SyncNow adopts config and waits for every enabled profile's default
// choices and each listed model's efforts (hidden from the docs in Rust).
func (c *ProfileCatalog) SyncNow(ctx context.Context, config *core.Config) {
	c.Sync(config)
	var waiting sync.WaitGroup
	for id := range config.EnabledProfiles() {
		waiting.Go(func() {
			choices, err := c.fetch(ctx, config, id, nil)
			if err != nil {
				return
			}
			for _, model := range choices.Models {
				value := model.Value
				_, _ = c.fetch(ctx, config, id, &value)
			}
		})
	}
	waiting.Wait()
}

// upgradeDefinition is one enabled profile as the legacy review upgrade saw
// it: its id, its capability key, and its `models` list. The key leaves
// `models` out, so the save also compares the list: a profile that stopped
// offering a chosen model must not get it saved as a reviewer.
type upgradeDefinition struct {
	id       string
	identity string
	models   core.ModelOffer
}

func upgradeDefinitions(config *core.Config) []upgradeDefinition {
	definitions := []upgradeDefinition{}
	for id, profile := range config.EnabledProfiles() {
		definitions = append(definitions, upgradeDefinition{id: id, identity: profile.CapabilitiesKey(id), models: profile.ModelOffer()})
	}
	return definitions
}

// upgradeDefinitionsEqual compares two upgrade views as Rust compares the
// `Vec<UpgradeDefinition>`.
func upgradeDefinitionsEqual(a, b []upgradeDefinition) bool {
	return slices.EqualFunc(a, b, func(a, b upgradeDefinition) bool {
		return a.id == b.id && a.identity == b.identity && modelOffersEqual(a.models, b.models)
	})
}

// Every probe records the home it staged, including disabled profiles
// whose only chance to notice an edit is an explicit request.
func definitionHomeKey(def *definition) (homeKey, error) {
	profile, err := def.config.Profiles[def.id].WithLocalHome()
	if err != nil {
		return homeKey{}, err
	}
	key := homeKey{path: profile.Home, kind: profile.Kind}
	if name := profile.CodexProfile; profile.Kind == core.HarnessKindCodex && name != nil && core.IsOverlayName(*name) {
		key.overlay = *name + core.OverlaySuffix
	}
	return key, nil
}

func definitionHomeDigest(def *definition) *[32]byte {
	home, err := definitionHomeKey(def)
	if err != nil {
		return nil
	}
	files, ok := pollHomeFiles(home, nil)
	if !ok {
		return nil
	}
	return &files.digest
}

// pollHomeFiles is the current catalog-input state of home. previous is the
// state the last watch pass saw: a regular input whose stat is unchanged
// keeps its content hash, so a pass that no edit touched reads no file. An
// input whose mtime is recent is re-hashed even when its stat matches:
// filesystems with one-second mtime granularity can hide a same-length
// rewrite inside an unchanged (mtime, size) pair. A hard I/O error on an
// input's metadata (an unreadable parent directory, say) returns false; the
// home keeps its previous state and is retried on the next pass rather than
// being treated as edited.
func pollHomeFiles(home homeKey, previous *homeFiles) (homeFiles, bool) {
	names := home.inputNames()
	// A previous state read for other inputs describes nothing here.
	if previous != nil && len(previous.inputs) != len(names) {
		previous = nil
	}
	inputs := make([]watchedInput, 0, len(names))
	contentChanged := previous == nil
	for index, name := range names {
		var previousInput *watchedInput
		if previous != nil {
			previousInput = &previous.inputs[index]
		}
		input, err := readWatchedInput(home.path, home.kind, name, previousInput)
		if err != nil {
			slog.Debug("home catalog watch skipped this pass", "home", home.path, "input", name, "error", err.Error())
			return homeFiles{}, false
		}
		if previousInput == nil || !previousInput.contentEq(input) {
			contentChanged = true
		}
		inputs = append(inputs, input)
	}
	var digest [32]byte
	if contentChanged {
		digest = homeDigest(names, inputs)
	} else {
		digest = previous.digest
	}
	return homeFiles{inputs: inputs, digest: digest}, true
}

// readWatchedInput is one catalog input as it is now. Only a metadata error
// other than a missing file is an error. Anything present that is not a
// regular file is watchedUnreadable without being opened, so a FIFO cannot
// block the watch; a regular file that cannot be read is too. previous lets a
// regular file whose stat is unchanged and not recently written keep its hash
// without being read.
func readWatchedInput(home string, kind core.HarnessKind, name string, previous *watchedInput) (watchedInput, error) {
	path := filepath.Join(home, name)
	var info os.FileInfo
	var err error
	if name == kind.AgentInstructionsFile() {
		path, info, err = kind.InheritedProfileEntry(home, name, core.CanonicalSkillSources(kind).HarnessHome)
	} else {
		info, err = os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return watchedInput{kind: watchedMissing}, nil
		}
	}
	if err != nil {
		return watchedInput{}, err
	}
	if info == nil {
		return watchedInput{kind: watchedMissing}, nil
	}
	if !info.Mode().IsRegular() {
		return watchedInput{kind: watchedUnreadable}, nil
	}
	stat := fileStat{path: path, mtime: info.ModTime().UnixNano(), hasMtime: true, size: uint64(info.Size())}
	mtime := time.Unix(0, stat.mtime)
	now := time.Now()
	recentlyWritten := !now.Before(mtime) && now.Sub(mtime) < recentEditWindow
	if !recentlyWritten && previous != nil && previous.kind == watchedRegular && previous.stat == stat {
		return *previous, nil
	}
	bytes, err := os.ReadFile(path)
	switch {
	case err == nil:
		return watchedInput{kind: watchedRegular, stat: stat, hash: sha256.Sum256(bytes)}, nil
	case errors.Is(err, fs.ErrNotExist):
		// Removed between the metadata and the read.
		return watchedInput{kind: watchedMissing}, nil
	default:
		return watchedInput{kind: watchedUnreadable}, nil
	}
}

// homeDigest is the identity of a home's catalog inputs: every input's name
// and either a marker for what is not a readable file or its content hash.
func homeDigest(names []string, inputs []watchedInput) [32]byte {
	hasher := sha256.New()
	for index, name := range names {
		hasher.Write([]byte(name))
		switch input := inputs[index]; input.kind {
		case watchedMissing:
			hasher.Write([]byte{0})
		case watchedRegular:
			hasher.Write([]byte{1})
			hasher.Write(input.hash[:])
		case watchedUnreadable:
			hasher.Write([]byte{2})
		}
	}
	var digest [32]byte
	copy(digest[:], hasher.Sum(nil))
	return digest
}

// TestConfig is a configuration with the named profiles enabled (Rust:
// `test_config`, hidden from the docs).
func TestConfig(profiles []ProfileCandidate) core.Config {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	for _, profile := range profiles {
		config.Profiles[profile.ID] = core.NewHarnessProfile(profile.Kind, filepath.Join("/home/agent", profile.ID))
	}
	return config
}

// CountingProbe is a probe that answers with the profile's own id and
// counts its calls, so a test can prove that a warm answer runs none. As in
// Rust, the call is counted when the catalog builds the attempt.
func CountingProbe(calls *atomic.Int64) Probe {
	return func(profile string) ProbeRun {
		calls.Add(1)
		return func(context.Context) (core.ProfileConfig, error) {
			return TestChoices(profile), nil
		}
	}
}

// TestChoices is the capabilities a fixture probe reports for a profile.
func TestChoices(profile string) core.ProfileConfig {
	model := profile + "-model"
	return core.ProfileConfig{
		Model:      &model,
		Models:     []core.SessionConfigChoice{{Value: profile + "-model", Name: profile + " model"}},
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 1_700_000_000,
	}
}
