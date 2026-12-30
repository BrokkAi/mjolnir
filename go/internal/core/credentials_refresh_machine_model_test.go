// Port of mj-core/src/credentials/refresh_machine/model.rs.
//
// Bounded model of one profile's shared login: who refreshes it, who may
// replace the stored copy, and what a crash or a lost reply leaves behind.
//
// The provider rotates a single-use refresh token: spending the latest one
// returns a new grant, spending any other revokes the family. A grant is a
// (family, stamp) pair; stamps rise with every issue, so freshness orders the
// copies of one family and says nothing about families.
//
// Every decision the production code makes with the pure functions of the
// refresh machine is made here with the same functions, on the bytes real
// credential files have for the harness under test: RefreshDecisionOf,
// RefreshDueAt, InstallOutcomeOf, LockSlot, RenewalWake, NeedsGrantTask,
// CredentialCopyForHarness and Reconcile. Mutants replace one decision with
// the defect a past fix removed.
//
// Actors, each its own process: two daemons sharing one home (the second only
// refreshes), the person's own CLI, the session's worker and the harness in
// it, and the provider. Each cross-process request takes effect at its
// receiver in one step and sits in flight until a reply step delivers it or a
// lost-reply or crash step drops it. A crash drops every volatile fact of the
// process and keeps the files, the provider's state and the locks that
// outlive their holder.
//
// Third-party behaviour is a parameter of the harness under test, from
// LockSlot (who takes which lock), CopiesOmitRefreshToken (who holds a
// refresh token) and the harness's own refresh rule (rmEnv.nativeRule), or of
// the scenario (single-use rotation).
//
// One renewal owner per login slot: the scheduled check and the usage query
// (WakeUsage) are two ways into the same Wanting, Locked and Decide steps of a
// daemon, and read and write the same record of the refresh token the
// provider refused (ownerRefused), which a restart forgets.
//
// Not modelled, and why: the lock wait budgets and stale thresholds (time
// only passes through Tick; a holder that died is replaced by BreakStale);
// the second half of a push after a pull (a later pass does it); Claude's own
// child process (the exchange runs in the daemon's actor, so a daemon crash
// cuts it, which is the worst case); who delivers a renewed login to
// sessions in time (L2's model).

package core

import (
	"encoding/json"
	"fmt"
	"iter"
	"strconv"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	rmRefreshers = 3
	// rmCLI is the person's own CLI: a refresher that is no daemon.
	rmCLI = 2
	// rmMaxNow is the ticks the clock may move: a login renewed at the first
	// is due again by the second.
	rmMaxNow uint8 = 2
	// rmMaxFlights bounds the requests in flight: one per request kind and
	// refresher.
	rmMaxFlights = 8
	// rmCodexRefreshInterval: Codex refreshes a login whose `last_refresh` is
	// older than this (`TOKEN_REFRESH_INTERVAL`, codex-auth-behaviour.md).
	rmCodexRefreshInterval = 8 * 24 * time.Hour
)

type rmMutant int

const (
	rmMutantNone rmMutant = iota
	// c94c68c0f, 84f4abdaa: session copies keep the refresh token, so a copy
	// and the daemon both spend it.
	rmMutantCopiesKeepRefreshToken
	// d8f21f06f: the refresher decides from the reading before the lock.
	rmMutantNoRereadUnderLock
	// d8f21f06f: aliases of one home do not share a lock.
	rmMutantLockKeyedByAlias
	// d8f21f06f: an install decides from a reading made before the wait.
	rmMutantInstallWithoutReread
	// An adopt ignores freshness.
	rmMutantAdoptsOlderCopy
	// e6cbd4100: a stripped copy replaces a logged-out host's login.
	rmMutantCanonicalAdoptsStrippedCopy
	// Before e6cbd4100: the host never adopts a session's newer grant.
	rmMutantCanonicalNeverAdoptsCopies
	// 04411db4d: a renewal holds no handoff admission.
	rmMutantRenewalIgnoresAdmission
	// eebac5bf2: a deadline of mj's own abandons an exchange after the spend.
	rmMutantExchangeDeadline
	// 3627ff9b4: a disabled profile with a live copy has no renewer.
	rmMutantNoRenewerForLiveCopies
	// 7ad7920cd: a renewal drops the profile's next check.
	rmMutantRenewalDropsSchedule
	// 11b72d272: the due rule never fires before expiry has passed.
	rmMutantDueRuleNeverFires
	// A deferral for a handoff is reported as a login to redo.
	rmMutantDeferralReportedAsSignIn
	// The renewal task forgets which refresh token the provider refused, and
	// sends it again (#1832).
	rmMutantRetriesRefusedToken
	// The usage query renews on its own, without the slot's refusal record.
	rmMutantUsagePathBypassesOwner
	// The unlocked first read does not go through the same decision as the
	// reread: a valid replacement found there fails the usage query.
	rmMutantFirstReadRejectsReplacement
	// A valid login without a refresh token, written by another process, is
	// not reused: the usage query that waited for the lock fails.
	rmMutantRejectsAccessOnlyReplacement
	// A login that is confirmed missing leaves the record of its refusal.
	rmMutantVanishedLoginKeepsRecord
	// A check that could not read the stored login ends the record, although
	// the refused token may be stored still.
	rmMutantUnreadableLoginClearsRecord
	// A caller dropped while the exchange runs takes the record of its
	// outcome with it: the exchange's own work does not record.
	rmMutantCancellationDropsRecord
	// A server error is recorded as a refusal, and the login is reported as
	// refused.
	rmMutantServerErrorStopsRenewal
	// A new login leaves the sign-in notice of the old one standing.
	rmMutantNoticeSurvivesLogin
	// The decision under the lock is judged at the time the refresher
	// decided to wait for it, not at the time it read the login. The wait is
	// the slot's and the lock's together: the model has one Wanting step for
	// both.
	rmMutantStaleClock
	// The proposed `auth.json.lock` hold spans the read from the worker.
	rmMutantCommitLockAcrossIo
	// The install flushes its replacement file and the directory while it
	// holds `auth.json.lock`.
	rmMutantFlushInsideCommitLock
	// The install takes `auth.json.lock` before it is queued for the
	// blocking thread that does the write.
	rmMutantCommitLockBeforeQueue
)

var rmMutantNames = [...]string{
	"None", "CopiesKeepRefreshToken", "NoRereadUnderLock", "LockKeyedByAlias",
	"InstallWithoutReread", "AdoptsOlderCopy", "CanonicalAdoptsStrippedCopy",
	"CanonicalNeverAdoptsCopies", "RenewalIgnoresAdmission", "ExchangeDeadline",
	"NoRenewerForLiveCopies", "RenewalDropsSchedule", "DueRuleNeverFires",
	"DeferralReportedAsSignIn", "RetriesRefusedToken", "UsagePathBypassesOwner",
	"FirstReadRejectsReplacement", "RejectsAccessOnlyReplacement",
	"VanishedLoginKeepsRecord", "UnreadableLoginClearsRecord",
	"CancellationDropsRecord", "ServerErrorStopsRenewal", "NoticeSurvivesLogin",
	"StaleClock", "CommitLockAcrossIo", "FlushInsideCommitLock",
	"CommitLockBeforeQueue",
}

func (m rmMutant) String() string { return rmMutantNames[m] }

// rmCommitLock is whether Mjolnir also takes the harness's own commit lock
// (Codex's `auth.json.lock`), and for how long. Production takes it wherever
// the lock table names one (rmCommitLockOf, #1839). The property
// commit_lock_is_never_held_across_io and its mutants say what such a hold
// must never include (another process's reply, a queue for a blocking
// thread, a flush), because Codex gives up on its commit after 5 s and drops
// a grant it has already spent.
type rmCommitLock int

const (
	// rmCommitLockNotTaken: Mjolnir's writes take no commit lock. Production has
	// this for Kimi, Muse and Claude, whose lost update is a known defect.
	rmCommitLockNotTaken rmCommitLock = iota
	// rmCommitLockLocal: one read-compare-write of the stored file.
	rmCommitLockLocal
)

// rmGrant is one grant: a login a provider issued.
type rmGrant struct {
	family uint8
	// stamp strictly rises with every issue, across families.
	stamp uint8
	// tick is the clock position (rmWorld.now) at which it was issued.
	tick uint8
	// refresh is whether the file holds the refresh token.
	refresh bool
}

// rmGrantLess is Rust's derived Ord on Grant.
func rmGrantLess(a, b rmGrant) bool {
	if a.family != b.family {
		return a.family < b.family
	}
	if a.stamp != b.stamp {
		return a.stamp < b.stamp
	}
	if a.tick != b.tick {
		return a.tick < b.tick
	}
	return !a.refresh && b.refresh
}

type rmOptGrant = modelOpt[rmGrant]

// rmRefreshFingerprint is the fingerprint a renewal owner keeps of a grant's
// refresh token: through the same function production uses.
func rmRefreshFingerprint(grant rmGrant) uint64 {
	return RefreshTokenFingerprint(fmt.Sprintf("refresh-%d-%d", grant.family, grant.stamp))
}

func rmBit(stamp uint8) uint16 { return 1 << stamp }

// rmEnv is what the harness under test is, and the numbers its files need.
type rmEnv struct {
	kind HarnessKind
	// lifeMs is how long an access token lives.
	lifeMs int64
	// tickMs is the time one tick moves: enough for a login to become due.
	tickMs int64
	// rotates: the provider rotates the refresh token on every spend.
	rotates bool
	// lockOf is the lock table entry for each refresher's view of the home.
	lockOf [rmRefreshers]int
	// staleOnCrash: a holder's death leaves its lock behind (directory
	// locks).
	staleOnCrash bool
	native       NativeLocking
	rule         RefreshRule
	hasRule      bool
	// nativeRule is the rule by which the harness itself (in the session, and
	// as the person's CLI) decides that a login is due.
	nativeRule RefreshRule
}

const (
	rmCanonicalDir = "/profile/home/credentials"
	rmAliasDir     = "/alias/home/credentials"
)

func rmNewEnv(kind HarnessKind, mutant rmMutant) rmEnv {
	var lifeMs int64
	switch kind {
	case HarnessKindClaude:
		lifeMs = 8 * 3600 * 1000
	case HarnessKindCodex:
		lifeMs = 10 * 24 * 3600 * 1000
	case HarnessKindKimi:
		lifeMs = 900 * 1000
	default:
		lifeMs = 3600 * 1000
	}
	rule, hasRule := kind.RefreshRule()
	var lead int64
	nativeRule := RefreshRuleAtExpiry
	if hasRule {
		lead = rule.LeadMs(&lifeMs)
		nativeRule = rule
	}
	if kind == HarnessKindCodex {
		// Codex refreshes once the access token's JWT has expired or
		// `last_refresh` is older than its interval. The model's token expires
		// a life after `last_refresh`, so the interval is a lead.
		nativeRule = RefreshRule{
			MinimumLeadMs: lifeMs - rmCodexRefreshInterval.Milliseconds(),
			UnitMs:        1,
			Inclusive:     false,
		}
	}
	spec, err := LockSlot(kind, rmCanonicalDir)
	if err != nil {
		panic(fmt.Sprintf("a lock slot: %v", err))
	}
	aliased, err := LockSlot(kind, rmAliasDir)
	if err != nil {
		panic(fmt.Sprintf("a lock slot: %v", err))
	}
	var lockOf [rmRefreshers]int
	if mutant == rmMutantLockKeyedByAlias {
		// The second daemon names the home by an alias, and the lock slot is
		// keyed by the name instead of by the resolved directory.
		if spec.Steps[0].Path() == aliased.Steps[0].Path() {
			panic("an alias names the same lock")
		}
		lockOf[1] = 1
	}
	stale := false
	for _, step := range spec.Steps {
		if _, directory := step.(LockStepDirectory); directory {
			stale = true
		}
	}
	return rmEnv{
		kind:   kind,
		lifeMs: lifeMs,
		// A login issued at tick 0 is due by tick 1, even with the stamp
		// offsets that keep freshness strictly ordered.
		tickMs:       lifeMs - lead + 16_000,
		rotates:      true,
		lockOf:       lockOf,
		staleOnCrash: stale,
		native:       spec.Native,
		rule:         rule,
		hasRule:      hasRule,
		nativeRule:   nativeRule,
	}
}

func (e *rmEnv) expiryMs(grant rmGrant) int64 {
	return e.nowMs(grant.tick) + e.lifeMs + int64(grant.stamp)*1000
}

func (e *rmEnv) bytes(grant rmGrant) []byte {
	freshness := e.nowMs(grant.tick) + int64(grant.stamp)*1000
	access := fmt.Sprintf("access-%d-%d", grant.family, grant.stamp)
	refresh := fmt.Sprintf("refresh-%d-%d", grant.family, grant.stamp)
	rfc3339 := func(ms int64) string {
		return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05Z")
	}
	var document map[string]any
	switch e.kind {
	case HarnessKindClaude:
		oauth := map[string]any{
			"accessToken": access,
			"expiresAt":   e.expiryMs(grant),
		}
		if grant.refresh {
			oauth["refreshToken"] = refresh
		}
		document = map[string]any{"claudeAiOauth": oauth}
	case HarnessKindCodex:
		// A copy without the grant keeps the key, empty: Codex rejects a
		// login whose `refresh_token` is missing.
		codexRefresh := ""
		if grant.refresh {
			codexRefresh = refresh
		}
		document = map[string]any{
			"auth_mode":    "chatgpt",
			"tokens":       map[string]any{"access_token": access, "refresh_token": codexRefresh},
			"last_refresh": rfc3339(freshness),
		}
	case HarnessKindKimi:
		document = map[string]any{
			"access_token":  access,
			"refresh_token": refresh,
			"expires_at":    e.expiryMs(grant) / 1000,
			"expires_in":    e.lifeMs / 1000,
		}
	default:
		document = map[string]any{
			"providers": map[string]any{"meta": map[string]any{
				"access_token":  access,
				"refresh_token": refresh,
				"expires_at":    e.expiryMs(grant) / 1000,
			}},
		}
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		panic(fmt.Sprintf("credential JSON: %v", err))
	}
	return encoded
}

// nowMs is the time at clock position now: tick now/2, and at an odd
// position the native point past it.
func (e *rmEnv) nowMs(now uint8) int64 {
	ms := e.tickMs * int64(now/2)
	if now%2 == 1 {
		ms += e.nativePointMs()
	}
	return ms
}

// nativePointMs is how far past a tick a login issued at the tick is due by
// the harness's own rule and not yet by the daemon's, or 0 when the harness's
// rule is not due first. The 16 s past the native lead cover the stamp
// offsets, as in tickMs; the daemon's longer lead keeps the point before it.
func (e *rmEnv) nativePointMs() int64 {
	native := e.nativeRule.LeadMs(&e.lifeMs)
	if !e.hasRule || native <= e.rule.LeadMs(&e.lifeMs) {
		return 0
	}
	return e.lifeMs - native + 16_000
}

// facts is what a refresher reads from grant.
func (e *rmEnv) facts(grant rmGrant, mutant rmMutant, refused *uint64) GrantFacts {
	expiresAtMs := e.expiryMs(grant)
	if mutant == rmMutantDueRuleNeverFires {
		expiresAtMs += 100 * e.tickMs
	}
	var lifetime *int64
	if e.kind == HarnessKindCodex || e.kind == HarnessKindKimi {
		life := e.lifeMs
		lifetime = &life
	}
	fingerprint := rmRefreshFingerprint(grant)
	return GrantFacts{
		Refreshable:        grant.refresh,
		ExpiresAtMs:        &expiresAtMs,
		LifetimeMs:         lifetime,
		Refusal:            RefreshRefusalNone,
		AccessPresent:      true,
		RefreshFingerprint: &fingerprint,
		RefusedFingerprint: refused,
	}
}

type rmOutcomeKey struct {
	policy   InstallPolicy
	current  rmOptGrant
	incoming rmGrant
}

type rmReconcileKey struct{ canon, copy rmOptGrant }

// rmCache: production decisions are pure, so each is computed once per input.
type rmCache struct {
	mu        sync.Mutex
	outcome   map[rmOutcomeKey]bool
	reconcile map[rmReconcileKey]SyncAction
	copyOf    map[rmGrant]rmGrant
}

type rmLockKind uint8

const (
	rmLockFree rmLockKind = iota
	rmLockHeld
	// rmLockDead: the holder died; a directory lock stays until it is broken.
	rmLockDead
)

type rmLock struct {
	kind   rmLockKind
	holder uint8
}

type rmStepKind uint8

const (
	rmStepIdle rmStepKind = iota
	// rmStepWanting: decided to refresh; waits for the lock. seen is the
	// reading made before the wait.
	rmStepWanting
	// rmStepLocked: holds the lock (when the refresher takes one) and reads
	// again.
	rmStepLocked
	// rmStepExchanging: the provider took the request; the reply is in
	// flight. token is the login whose refresh token was spent.
	rmStepExchanging
	// rmStepPersisting: the reply came; the new login is not stored yet.
	rmStepPersisting
)

// rmStep is a refresher's progress. Daemons 0 and 1 and the person's CLI share
// it.
type rmStep struct {
	kind rmStepKind
	seen rmGrant
	// at is the tick at which it decided.
	at uint8
	// usage: a usage query asked, not the scheduled check.
	usage bool
	token rmGrant
	new   rmGrant
	// early: the person's CLI spent token while the daemon's rule did not
	// yet hold it due.
	early bool
}

// admitted: holds the daemon's handoff admission.
func (s rmStep) admitted() bool { return s.kind != rmStepIdle }

type rmRefresher struct {
	step rmStep
	// armed: the renewal task will wake again.
	armed    bool
	draining bool
	// cancelled: the caller that started this renewal was dropped while the
	// exchange runs. The exchange itself carries on.
	cancelled bool
}

type rmSyncKind uint8

const (
	rmSyncIdle rmSyncKind = iota
	// rmSyncAsked: the worker's snapshot is in flight.
	rmSyncAsked
	rmSyncKnown
	// rmSyncPushing: an install is in flight.
	rmSyncPushing
	// rmSyncReading: the worker's copy is in flight.
	rmSyncReading
	// rmSyncPulled: the copy is in hand; adopt it into the profile.
	rmSyncPulled
	// rmSyncQueued: the profile's lock is held and the install is queued for
	// a blocking thread, which may be delayed arbitrarily.
	rmSyncQueued
	// rmSyncStaging: the install runs on its blocking thread and writes and
	// flushes the replacement beside the file. Slow, and outside the commit
	// lock.
	rmSyncStaging
	// rmSyncAdopting: decided to replace the profile's login; the rename is
	// next.
	rmSyncAdopting
	// rmSyncSyncing: the rename is done and the commit lock released; the
	// directory flush that makes it durable is in progress. A crash before it
	// may lose the rename, which keeps the old login.
	rmSyncSyncing
)

// rmSync is the coordinator's pass over the session, in daemon 0.
type rmSync struct {
	kind     rmSyncKind
	seen     rmOptGrant
	copy     rmOptGrant
	incoming rmGrant
}

type rmHarnessKind uint8

const (
	rmHarnessIdle rmHarnessKind = iota
	rmHarnessExchanging
	rmHarnessPersisting
)

type rmHarness struct {
	kind  rmHarnessKind
	token rmGrant
	new   rmGrant
	// early: spent while the daemon's rule did not yet hold token due.
	early bool
}

type rmSpender struct {
	kind uint8 // 0 daemon, 1 CLI, 2 harness
	d    uint8
}

type rmRequestKind uint8

const (
	// rmReqExchange: a refresher's exchange at the provider.
	rmReqExchange rmRequestKind = iota
	// rmReqHarnessExchange: the harness's exchange at the provider.
	rmReqHarnessExchange
	// rmReqState: the coordinator asks the worker for its login's snapshot.
	rmReqState
	rmReqInstall
	rmReqRead
)

// rmRequest is every request that crosses a process boundary.
type rmRequest struct {
	kind rmRequestKind
	r    uint8
}

func rmRequestLess(a, b rmRequest) bool {
	if a.kind != b.kind {
		return a.kind < b.kind
	}
	return a.r < b.r
}

type rmOutcome uint8

const (
	rmOutcomeDone rmOutcome = iota
	// rmOutcomeRefused: the provider refused the refresh token (HTTP 400, 401
	// or 403).
	rmOutcomeRefused
	// rmOutcomeFailed: the provider answered a server error (HTTP 5xx):
	// nothing was spent.
	rmOutcomeFailed
)

type rmFlight struct {
	request rmRequest
	outcome rmOutcome
	// grant is what the reply carries: the new login, or a copy.
	grant rmOptGrant
	// spent is the stamp of the refresh token the request spent, when it
	// spent one.
	spent uint8
}

// rmFlightLess is Rust's derived Ord on Flight.
func rmFlightLess(a, b rmFlight) bool {
	if a.request != b.request {
		return rmRequestLess(a.request, b.request)
	}
	if a.outcome != b.outcome {
		return a.outcome < b.outcome
	}
	if a.grant != b.grant {
		if a.grant.ok != b.grant.ok {
			return !a.grant.ok
		}
		return rmGrantLess(a.grant.v, b.grant.v)
	}
	return a.spent < b.spent
}

// rmFlights is the sorted set of requests in flight (Rust's Vec<Flight>) in
// a fixed array, so a state is a comparable value.
type rmFlights struct {
	n     uint8
	items [rmMaxFlights]rmFlight
}

func (f *rmFlights) push(flight rmFlight) {
	if int(f.n) == rmMaxFlights {
		panic("more requests in flight than the model allows for")
	}
	f.items[f.n] = flight
	f.n++
}

func (f *rmFlights) send(flight rmFlight) {
	f.push(flight)
	live := f.items[:f.n]
	sort.SliceStable(live, func(i, j int) bool { return rmFlightLess(live[i], live[j]) })
}

// position is the index of the first flight of request.
func (f *rmFlights) position(request rmRequest) (int, bool) {
	for i := 0; i < int(f.n); i++ {
		if f.items[i].request == request {
			return i, true
		}
	}
	return 0, false
}

func (f *rmFlights) remove(at int) rmFlight {
	flight := f.items[at]
	copy(f.items[at:], f.items[at+1:f.n])
	f.n--
	f.items[f.n] = rmFlight{}
	return flight
}

func (f *rmFlights) list() []rmFlight {
	return append([]rmFlight(nil), f.items[:f.n]...)
}

type rmWorld struct {
	// Files and the provider: durable.
	canon     rmOptGrant
	copy      rmOptGrant
	latest    [2]uint8
	revoked   [2]bool
	nextStamp uint8
	// now is the clock position: tick now/2, and at an odd position the point
	// past it where a login issued at the tick is due by the harness's own
	// rule and not yet by the daemon's (rmEnv.nativePointMs).
	now uint8
	// locks is the profile's slot lock, by the name each refresher knows it
	// by.
	locks [2]rmLock
	// Processes: volatile.
	refreshers  [rmRefreshers]rmRefresher
	sync        rmSync
	harness     rmHarness
	workerAlive bool
	flights     rmFlights
	// The user-visible state.
	visible      bool
	signedFamily uint8
	// Ghosts the properties read.
	canonFloor uint8
	// lost: stamps whose successor was never stored.
	lost uint16
	// spent: stamps spent at the provider.
	spent uint16
	// outsider: stamps spent by a process outside the lock protocol.
	outsider            uint16
	reuseUnexplained    bool
	olderReplaced       bool
	strippedAdopted     bool
	abandonedAfterSpend bool
	handoffCancelled    bool
	// Witnesses.
	firedDaemonCrash bool
	firedWorkerCrash bool
	lostReplies      uint16
	reuseSkipped     bool
	// reusedWhileDue: a refresher reused a login that was already due when it
	// was read.
	reusedWhileDue bool
	// usageFailedOnValidLogin: a usage query failed although the login it
	// reread could be used.
	usageFailedOnValidLogin bool
	// checked: a check on daemon 0 has ended since the stored login last
	// changed.
	checked bool
	// usageRenewed: a usage query renewed the login.
	usageRenewed bool
	// nativeFirst: a daemon began an exchange while a native one, begun
	// before the daemon's rule held its login due, was in flight.
	nativeFirst bool
	// refusedSeen: per daemon, the refresh tokens it has seen the provider
	// refuse since it started.
	refusedSeen [rmRefreshers]uint16
	// ownerRefused: per daemon, the refresh token its renewal owner recorded
	// as refused for good, until the stored login changes or the daemon
	// restarts. One record for the login slot, read by the scheduled check
	// and the usage query alike.
	ownerRefused [2]rmOptGrant
	// retriedRefused: a daemon spent a refresh token it had seen the provider
	// refuse.
	retriedRefused bool
	// skippedRefused: a later decision, scheduled or usage, returned Refused
	// for a recorded refusal: the skip happened, not just the record.
	skippedRefused bool
	renewed        bool
	adopted        bool
	installed      bool
	staleBroken    bool
	commitTimedOut bool
}

type rmBudget struct {
	crash, workerCrash, lost, spends, harnessSpends, ticks, passes, logins, cli, handoffs uint8
	// usage: usage queries that renew the login themselves.
	usage uint8
	// serverErrors: exchanges the provider answers with a server error.
	serverErrors uint8
	// cancels: callers dropped while their exchange runs.
	cancels uint8
	// logouts: times the person signs out: the stored login is confirmed
	// missing.
	logouts uint8
	// unreadable: checks that cannot read the stored login (an I/O error, an
	// unreadable Keychain, a document that does not parse).
	unreadable uint8
}

// rmFaults is the environment faults every scenario allows, and no other
// action. A scenario switches on the actions it needs and may raise a fault,
// but never lower one: InitStates refuses a model that does.
func rmFaults() rmBudget {
	return rmBudget{crash: 1, workerCrash: 1, lost: 1}
}

type rmState struct {
	world  rmWorld
	budget rmBudget
}

type rmActionKind uint8

const (
	rmActTick rmActionKind = iota
	// rmActTickNative: the clock reaches the point where a login issued at the
	// tick is due by the harness's own rule, and not yet by the daemon's.
	rmActTickNative
	rmActWake
	// rmActWakeUsage: a usage query finds the login expired and renews it
	// itself.
	rmActWakeUsage
	// rmActCancel: the caller of a renewal is dropped while its exchange runs.
	rmActCancel
	// rmActLogout: the person signs out: the stored login is confirmed
	// missing.
	rmActLogout
	// rmActCheckUnreadable: a check cannot read the stored login.
	rmActCheckUnreadable
	// rmActCheck: a check finds nothing due and reconciles the record with the
	// login.
	rmActCheck
	// rmActSkipRefused: a scheduled check's decision is Refused: it sends
	// nothing.
	rmActSkipRefused
	// rmActDecideTransient: the provider answers this exchange with a server
	// error.
	rmActDecideTransient
	// rmActWakeDeferred: a deferral reported as a login to redo (mutant
	// only).
	rmActWakeDeferred
	rmActAcquire
	rmActDecide
	rmActPersist
	// rmActExchangeDeadline: mj's own deadline abandons an exchange (mutant
	// only).
	rmActExchangeDeadline
	// rmActCommitTimedOut: the harness's commit lock stays held past its
	// bound.
	rmActCommitTimedOut
	rmActBeginHandoff
	rmActFinishHandoff
	rmActSyncBegin
	rmActSyncDecide
	rmActSyncPush
	rmActSyncPull
	rmActAdopt
	// rmActAdoptRun: the queued install runs: it reads, compares, and
	// decides.
	rmActAdoptRun
	// rmActAdoptStage: the replacement is staged: the install takes the
	// commit lock.
	rmActAdoptStage
	// rmActAdoptSync: the directory flush ends.
	rmActAdoptSync
	rmActAdoptWrite
	rmActHarnessWake
	rmActHarnessPersist
	rmActLogin
	rmActDaemonCrash
	rmActWorkerCrash
	rmActWorkerRecover
	rmActBreakStale
	rmActDeliver
	rmActLose
)

var rmActionNames = [...]string{
	"Tick", "TickNative", "Wake", "WakeUsage", "Cancel", "Logout", "CheckUnreadable", "Check",
	"SkipRefused", "DecideTransient", "WakeDeferred", "Acquire", "Decide", "Persist",
	"ExchangeDeadline", "CommitTimedOut", "BeginHandoff", "FinishHandoff",
	"SyncBegin", "SyncDecide", "SyncPush", "SyncPull", "Adopt", "AdoptRun",
	"AdoptStage", "AdoptSync", "AdoptWrite", "HarnessWake", "HarnessPersist",
	"Login", "DaemonCrash", "WorkerCrash", "WorkerRecover", "BreakStale",
	"Deliver", "Lose",
}

// rmAction is Action: some carry a refresher or lock index, Deliver and Lose
// a request.
type rmAction struct {
	kind rmActionKind
	n    int
	req  rmRequest
}

func (a rmAction) String() string {
	switch a.kind {
	case rmActWake, rmActCancel, rmActDecideTransient, rmActWakeDeferred, rmActAcquire,
		rmActDecide, rmActPersist, rmActExchangeDeadline, rmActCommitTimedOut,
		rmActBeginHandoff, rmActFinishHandoff, rmActDaemonCrash, rmActBreakStale:
		return fmt.Sprintf("%s(%d)", rmActionNames[a.kind], a.n)
	case rmActDeliver, rmActLose:
		return fmt.Sprintf("%s(%v)", rmActionNames[a.kind], a.req)
	case rmActTick, rmActTickNative, rmActWakeUsage, rmActLogout, rmActCheckUnreadable, rmActCheck,
		rmActSkipRefused, rmActSyncBegin, rmActSyncDecide, rmActSyncPush,
		rmActSyncPull, rmActAdopt, rmActAdoptRun, rmActAdoptStage, rmActAdoptSync,
		rmActAdoptWrite, rmActHarnessWake, rmActHarnessPersist, rmActLogin,
		rmActWorkerCrash, rmActWorkerRecover:
	}
	return rmActionNames[a.kind]
}

// rmInit is what a scenario starts with.
type rmInit struct {
	canon rmOptGrant
	copy  rmOptGrant
}

type rmLogin struct {
	mutant rmMutant
	env    rmEnv
	// enabled: the profile is enabled: the quota probe and the grant task
	// serve it.
	enabled bool
	// secondDaemon: daemon 1 shares the home and refreshes too.
	secondDaemon bool
	commitLock   rmCommitLock
	// accessOnlyLogin: the login the person signs in with holds no refresh
	// token.
	accessOnlyLogin bool
	init            []rmInit
	budget          rmBudget
	cache           *rmCache
}

var rmOld = rmGrant{family: 0, stamp: 1, tick: 0, refresh: true}

func rmScenario(kind HarnessKind, mutant rmMutant, actions func(*rmBudget)) rmLogin {
	// Every scenario starts with each environment fault once; actions adds
	// what the scenario does. InitStates refuses a model with a fault at zero,
	// so no scenario or test can turn one off.
	budget := rmFaults()
	actions(&budget)
	env := rmNewEnv(kind, mutant)
	model := rmLogin{
		mutant:     mutant,
		env:        env,
		enabled:    true,
		commitLock: rmCommitLockOf(env.native),
		budget:     budget,
		cache: &rmCache{
			outcome:   map[rmOutcomeKey]bool{},
			reconcile: map[rmReconcileKey]SyncAction{},
			copyOf:    map[rmGrant]rmGrant{},
		},
	}
	// A session started from the host's login and holds its copy.
	model.init = []rmInit{{canon: modelSome(rmOld), copy: modelSome(model.copyOf(rmOld))}}
	return model
}

// rmRefreshScenario: two daemons share the home; the first coordinates the
// session. A refresh, a lost grant, a reread under the lock, a push and a
// pull.
func rmRefreshScenario(kind HarnessKind, mutant rmMutant) rmLogin {
	model := rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 2
		b.ticks = 2
		b.passes = 2
	})
	model.secondDaemon = true
	return model
}

// rmCopies: the harness in the session refreshes its copy where the copy
// holds a refresh token, beside the daemon's own refresh.
func rmCopies(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 1
		b.harnessSpends = 1
		b.ticks = 1
		b.passes = 2
	})
}

// rmOutsider: the person's own CLI refreshes the same login without the
// daemon's help.
func rmOutsider(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 2
		b.cli = 1
		b.ticks = 2
		b.passes = 2
	})
}

// rmSchedule: one daemon, a login that falls due twice: each renewal arms the
// next check.
func rmSchedule(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 3
		b.ticks = 2
	})
}

// rmRefusal: a renewal whose result is lost leaves a spent token; the
// provider refuses it, and the person then signs in again.
func rmRefusal(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 3
		b.ticks = 2
		b.logins = 1
		b.passes = 1
	})
}

// rmUsage: the daemon's scheduled check and a usage query that finds the
// login expired renew through one owner, and the provider answers with a
// refusal or a server error.
func rmUsage(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 3
		b.ticks = 2
		b.usage = 2
		b.serverErrors = 1
		b.cancels = 1
	})
}

// rmAccessOnly: a usage query finds the login expired, and the person signs
// in with a login that holds no refresh token.
func rmAccessOnly(kind HarnessKind, mutant rmMutant) rmLogin {
	model := rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 2
		b.ticks = 2
		b.usage = 1
		b.logins = 1
	})
	model.accessOnlyLogin = true
	return model
}

// rmSignout: the person signs out after the provider refused the login, and a
// check meets a login it cannot read.
func rmSignout(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 3
		b.ticks = 2
		b.logouts = 1
		b.unreadable = 1
	})
}

// rmRefreshingLogin: the person signs in again while a renewal is in flight.
func rmRefreshingLogin(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 1
		b.ticks = 1
		b.logins = 1
	})
}

// rmHandoff: a handoff drains the daemon while renewals run.
func rmHandoff(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 2
		b.ticks = 1
		b.handoffs = 1
	})
}

// rmDisabled: a disabled profile whose session still holds a copy.
func rmDisabled(kind HarnessKind, mutant rmMutant) rmLogin {
	model := rmScenario(kind, mutant, func(b *rmBudget) {
		b.spends = 2
		b.ticks = 1
	})
	model.enabled = false
	return model
}

// rmSwitch: the person signs in to another account while a copy of the old
// one lives; the harness in the session may refresh it.
func rmSwitch(kind HarnessKind, mutant rmMutant) rmLogin {
	return rmScenario(kind, mutant, func(b *rmBudget) {
		b.harnessSpends = 1
		b.ticks = 1
		b.passes = 3
		b.logins = 1
	})
}

// rmLegacySwitch: rmSwitch for a copy staged before the daemon became the only
// refresher, which still holds the refresh token and so can be refreshed in
// the session until the sync replaces it. Shows what a stripped harness's
// copies no longer do: win a race against the person's login (the commit-lock
// mutants).
func rmLegacySwitch(kind HarnessKind, mutant rmMutant) rmLogin {
	model := rmSwitch(kind, mutant)
	model.init = []rmInit{{canon: modelSome(rmOld), copy: modelSome(rmOld)}}
	return model
}

// rmAdoption: a session copy that holds a grant newer than the host's, and a
// copy beside a host that logged out.
func rmAdoption(kind HarnessKind, mutant rmMutant) rmLogin {
	model := rmScenario(kind, mutant, func(b *rmBudget) {
		b.passes = 2
		b.ticks = 1
	})
	model.enabled = false
	newer := rmOld
	newer.stamp = 2
	newer.tick = 2 // tick 1
	model.init = []rmInit{
		{canon: modelSome(rmOld), copy: modelSome(newer)},
		{copy: modelSome(model.copyOf(newer))},
	}
	return model
}

// ----- production decisions, by the abstract grant ---------------------------

func (m rmLogin) snapshot(grant rmOptGrant) (CredentialSnapshot, []byte) {
	if grant.ok {
		bytes := m.env.bytes(grant.v)
		return CredentialSnapshotOf(m.env.kind, bytes), bytes
	}
	return CredentialSnapshotAbsent(), nil
}

// copyOf is the copy a session is handed from the host's login: through the
// same function the staging and the push call.
func (m rmLogin) copyOf(grant rmGrant) rmGrant {
	m.cache.mu.Lock()
	defer m.cache.mu.Unlock()
	if m.mutant == rmMutantCopiesKeepRefreshToken {
		return grant
	}
	if copied, found := m.cache.copyOf[grant]; found {
		return copied
	}
	bytes := m.env.bytes(grant)
	stripped := CredentialCopyForHarness(m.env.kind, bytes)
	copied := grant
	copied.refresh = grant.refresh && string(stripped) == string(bytes)
	m.cache.copyOf[grant] = copied
	return copied
}

func (m rmLogin) replaces(policy InstallPolicy, current rmOptGrant, incoming rmGrant) bool {
	m.cache.mu.Lock()
	defer m.cache.mu.Unlock()
	key := rmOutcomeKey{policy, current, incoming}
	if replaces, found := m.cache.outcome[key]; found {
		return replaces
	}
	snapshot, currentBytes := m.snapshot(current)
	incomingBytes := m.env.bytes(incoming)
	incomingSnapshot := CredentialSnapshotOf(m.env.kind, incomingBytes)
	replaces := InstallOutcomeOf(policy, m.env.kind, &snapshot, currentBytes, &incomingSnapshot, incomingBytes) ==
		InstallOutcomeReplace
	m.cache.outcome[key] = replaces
	return replaces
}

func (m rmLogin) syncAction(canon, copy rmOptGrant) SyncAction {
	m.cache.mu.Lock()
	defer m.cache.mu.Unlock()
	key := rmReconcileKey{canon, copy}
	if action, found := m.cache.reconcile[key]; found {
		return action
	}
	canonSnapshot, _ := m.snapshot(canon)
	copySnapshot, _ := m.snapshot(copy)
	action := Reconcile(&canonSnapshot, &copySnapshot)
	m.cache.reconcile[key] = action
	return action
}

// adoptReplaces is whether the profile's installer replaces current with
// incoming.
func (m rmLogin) adoptReplaces(current rmOptGrant, incoming rmGrant) bool {
	switch m.mutant {
	case rmMutantAdoptsOlderCopy:
		return true
	case rmMutantCanonicalNeverAdoptsCopies:
		return false
	case rmMutantCanonicalAdoptsStrippedCopy:
		return m.replaces(InstallPolicySessionCopy, current, incoming)
	default:
		return m.replaces(InstallPolicyCanonical, current, incoming)
	}
}

// renewer is which refreshers the daemon has for this profile.
func (m rmLogin) renewer(liveCopy bool) bool {
	live := liveCopy && m.mutant != rmMutantNoRenewerForLiveCopies
	if m.env.kind.CopiesOmitRefreshToken() {
		return NeedsGrantTask(m.env.kind, m.enabled, live)
	}
	return m.enabled
}

type rmDecisionKind uint8

const (
	rmDecisionWait rmDecisionKind = iota
	rmDecisionDefer
	rmDecisionLock
	rmDecisionReuse
	rmDecisionExchange
	rmDecisionRefused
)

func rmKindOf(decision RefreshDecision) rmDecisionKind {
	switch decision.(type) {
	case RefreshDecisionWait:
		return rmDecisionWait
	case RefreshDecisionDefer:
		return rmDecisionDefer
	case RefreshDecisionLock:
		return rmDecisionLock
	case RefreshDecisionReuse:
		return rmDecisionReuse
	case RefreshDecisionExchange:
		return rmDecisionExchange
	case RefreshDecisionRefused:
		return rmDecisionRefused
	}
	panic("unclassified refresh decision")
}

func (m rmLogin) decision(
	r int,
	first rmGrant,
	admission RefreshAdmission,
	reread rmOptGrant,
	now uint8,
	usage bool,
	refused rmOptGrant,
) rmDecisionKind {
	// A usage query renews no earlier than it must; the person's CLI renews
	// by the harness's own rule.
	rule := RefreshRuleAtExpiry
	switch {
	case usage:
	case !m.env.hasRule:
		panic("a harness the daemon refreshes")
	case r == rmCLI:
		rule = m.env.nativeRule
	default:
		rule = m.env.rule
	}
	var refusedFingerprint *uint64
	if refused.ok {
		fingerprint := rmRefreshFingerprint(refused.v)
		refusedFingerprint = &fingerprint
	}
	firstFacts := m.env.facts(first, m.mutant, refusedFingerprint)
	var rereadFacts *GrantFacts
	if reread.ok {
		facts := m.env.facts(reread.v, m.mutant, refusedFingerprint)
		rereadFacts = &facts
	}
	decision := rmKindOf(RefreshDecisionOf(rule, &firstFacts, m.env.nowMs(now), admission, rereadFacts))
	// The first read is not asked: a usage query rejects a valid login it
	// finds already replaced, refreshable or not.
	if m.mutant == rmMutantFirstReadRejectsReplacement && usage && !reread.ok &&
		decision == rmDecisionReuse {
		return rmDecisionWait
	}
	// The old behaviour: a replacement without a refresh token is nothing to
	// use, even when its access token is good.
	if m.mutant == rmMutantRejectsAccessOnlyReplacement && decision == rmDecisionReuse &&
		rereadFacts != nil && !rereadFacts.Refreshable {
		return rmDecisionWait
	}
	return decision
}

// daemonDue is whether grant is due by the daemon's rule.
func (m rmLogin) daemonDue(w *rmWorld, grant rmGrant) bool {
	rule := RefreshRuleAtExpiry
	if m.env.hasRule {
		rule = m.env.rule
	}
	return m.dueBy(rule, w, grant)
}

// nativeDue is whether grant is due, the way the harness itself decides.
func (m rmLogin) nativeDue(w *rmWorld, grant rmGrant) bool {
	return m.dueBy(m.env.nativeRule, w, grant)
}

func (m rmLogin) dueBy(rule RefreshRule, w *rmWorld, grant rmGrant) bool {
	facts := m.env.facts(grant, rmMutantNone, nil)
	dueAt, ok := RefreshDueAt(rule, &facts)
	return ok && dueAt <= m.env.nowMs(w.now)
}

func rmLiveCopy(w *rmWorld) bool { return w.copy.ok }

// rmCommitLockOf is the commit lock Mjolnir's writes take for a slot, as the
// production lock table names it: the harness's own commit lock where
// NativeLockingCommitOnly records one (Codex, #1839), none otherwise.
func rmCommitLockOf(native NativeLocking) rmCommitLock {
	if _, only := native.(NativeLockingCommitOnly); only {
		return rmCommitLockLocal
	}
	return rmCommitLockNotTaken
}

// withCommitLock is the same model with the commit lock set explicitly.
func (m rmLogin) withCommitLock(lock rmCommitLock) rmLogin {
	m.commitLock = lock
	return m
}

// commitHeld is whether the harness's own commit lock is held by this
// daemon's pass: across one read-compare-write, or (the mutant) from the
// pass's first request to its last.
func (m rmLogin) commitHeld(w *rmWorld) bool {
	switch m.commitLock {
	case rmCommitLockNotTaken:
		return false
	case rmCommitLockLocal:
		switch m.mutant {
		case rmMutantCommitLockAcrossIo:
			return w.sync.kind != rmSyncIdle
		case rmMutantCommitLockBeforeQueue:
			return w.sync.kind == rmSyncQueued || w.sync.kind == rmSyncStaging || w.sync.kind == rmSyncAdopting
		case rmMutantFlushInsideCommitLock:
			return w.sync.kind == rmSyncStaging || w.sync.kind == rmSyncAdopting || w.sync.kind == rmSyncSyncing
		default:
			return w.sync.kind == rmSyncAdopting
		}
	}
	panic("unclassified commit lock")
}

// rmWaitsOnOthers: the pass waits on something that can take arbitrarily
// long: another process, a queue for a blocking thread, or the disk.
func rmWaitsOnOthers(sync rmSync) bool {
	switch sync.kind {
	case rmSyncAsked, rmSyncPushing, rmSyncReading, rmSyncQueued, rmSyncStaging, rmSyncSyncing:
		return true
	case rmSyncIdle, rmSyncKnown, rmSyncPulled, rmSyncAdopting:
	}
	return false
}

// quiescent: nothing the processes themselves can do is left: the run has
// settled whatever the environment may still do (another crash, a login, a
// lost reply). A protocol that settles only because a later crash restarts
// its tasks has not settled.
func (m rmLogin) quiescent(s rmState) bool {
	timeOver := s.budget.ticks == 0 || s.world.now/2 == rmMaxNow
	if !timeOver {
		return false
	}
	for _, action := range m.Actions(s) {
		switch action.kind {
		case rmActTick, rmActDaemonCrash, rmActWorkerCrash, rmActLose, rmActLogin,
			rmActTickNative, rmActWakeUsage, rmActCancel, rmActLogout, rmActSkipRefused,
			rmActCheckUnreadable, rmActBeginHandoff:
		default:
			return false
		}
	}
	return true
}

// converged: the session holds what the host would hand it: a pass has
// nothing to do.
func (m rmLogin) converged(w *rmWorld) bool {
	if !w.canon.ok {
		return !w.copy.ok
	}
	return w.copy == modelSome(m.copyOf(w.canon.v))
}

func (m rmLogin) cliTakesLock() bool {
	_, same := m.env.native.(NativeLockingSameLocks)
	return same
}

func (m rmLogin) commitOnly() bool {
	_, only := m.env.native.(NativeLockingCommitOnly)
	return only
}

// takesLock: the refresher takes the profile's lock.
func (m rmLogin) takesLock(r int) bool { return r != rmCLI || m.cliTakesLock() }

func (m rmLogin) lockIndex(r int) int { return m.env.lockOf[r] }

func (m rmLogin) daemonExists(r int) bool { return r == 0 || (r == 1 && m.secondDaemon) }

// expectedRecord is whether the slot's record should hold a refusal: the
// provider refused the refresh token the stored login holds (a ghost of the
// daemon's history, not its record), and nothing else.
func (w *rmWorld) expectedRecord() bool {
	return w.canon.ok && w.refusedSeen[0]&rmBit(w.canon.v.stamp) != 0
}

// reconcileRecord: a check reads the stored login and reconciles the owner's
// record with it: the record holds only while the stored login's refresh
// token is the refused one, and ends when the login changed or is confirmed
// missing.
func (m rmLogin) reconcileRecord(w *rmWorld) {
	if !w.ownerRefused[0].ok {
		return
	}
	refused := w.ownerRefused[0].v
	var stale bool
	if !w.canon.ok {
		stale = m.mutant != rmMutantVanishedLoginKeepsRecord
	} else {
		stale = rmRefreshFingerprint(w.canon.v) != rmRefreshFingerprint(refused)
	}
	if stale {
		w.ownerRefused[0] = rmOptGrant{}
	}
}

// checkEnded: a check on daemon r ended: whatever it found, it reconciled the
// record with the stored login first.
func (m rmLogin) checkEnded(w *rmWorld, r int) {
	if r == 0 {
		m.reconcileRecord(w)
		w.checked = true
	}
}

// wantsRefresh is whether refresher r may start a refresh now.
func (m rmLogin) wantsRefresh(s rmState, r int) (rmGrant, rmDecisionKind, bool) {
	w := &s.world
	rs := &w.refreshers[r]
	if rs.step.kind != rmStepIdle || s.budget.spends == 0 {
		return rmGrant{}, 0, false
	}
	if !w.canon.ok {
		return rmGrant{}, 0, false
	}
	first := w.canon.v
	if r == rmCLI {
		if s.budget.cli == 0 {
			return rmGrant{}, 0, false
		}
	} else {
		// A refusal does not stop the renewal task, which rechecks after its
		// interval whatever the last check found.
		if !m.daemonExists(r) || !rs.armed {
			return rmGrant{}, 0, false
		}
		if !m.renewer(r == 0 && rmLiveCopy(w)) {
			return rmGrant{}, 0, false
		}
	}
	admission := RefreshAdmissionOpen
	if rs.draining {
		admission = RefreshAdmissionDraining
	}
	return first, m.decision(r, first, admission, rmOptGrant{}, w.now, false, m.refusedFor(w, r, false)), true
}

// refusedFor is the refresh token the renewal owner of daemon r's slot
// recorded as refused, as the path asking sees it. Both paths read the one
// record; the mutants make one path or all paths forget it.
func (m rmLogin) refusedFor(w *rmWorld, r int, usage bool) rmOptGrant {
	if r >= 2 || m.mutant == rmMutantRetriesRefusedToken ||
		(usage && m.mutant == rmMutantUsagePathBypassesOwner) {
		return rmOptGrant{}
	}
	return w.ownerRefused[r]
}

// usageRead is what a usage query on daemon 0 does with the login it reads:
// use it, renew it, or find nothing it can use.
func (m rmLogin) usageRead(s rmState) (rmGrant, rmDecisionKind, bool) {
	w := &s.world
	rs := &w.refreshers[0]
	if rs.step.kind != rmStepIdle || s.budget.usage == 0 {
		return rmGrant{}, 0, false
	}
	if !w.canon.ok {
		return rmGrant{}, 0, false
	}
	first := w.canon.v
	admission := RefreshAdmissionOpen
	if rs.draining {
		admission = RefreshAdmissionDraining
	}
	decision := m.decision(0, first, admission, rmOptGrant{}, w.now, true, m.refusedFor(w, 0, true))
	return first, decision, true
}

// providerSpend: the provider takes a spend of token's refresh token.
func (m rmLogin) providerSpend(w *rmWorld, token rmGrant, spender rmSpender) rmFlight {
	family := int(token.family)
	var request rmRequest
	switch spender.kind {
	case 2:
		request = rmRequest{kind: rmReqHarnessExchange}
	case 0:
		request = rmRequest{kind: rmReqExchange, r: spender.d}
	default:
		request = rmRequest{kind: rmReqExchange, r: rmCLI}
	}
	refused := rmFlight{request: request, outcome: rmOutcomeRefused, spent: token.stamp}
	reused := m.env.rotates && w.latest[family] != token.stamp
	w.spent |= rmBit(token.stamp)
	// A process outside the lock protocol (the person's CLI, where the harness
	// does not take Mjolnir's lock) may spend a token another refresher spends
	// under it.
	if spender.kind == 1 && !m.cliTakesLock() {
		w.outsider |= rmBit(token.stamp)
	}
	if m.env.rotates && w.revoked[family] {
		return refused
	}
	if reused {
		w.revoked[family] = true
		// A token may be spent twice when its first spend's result never
		// reached a file, or when a process outside the lock spent it.
		if (w.lost|w.outsider)&rmBit(token.stamp) == 0 {
			w.reuseUnexplained = true
		}
		return refused
	}
	grant := rmGrant{family: token.family, stamp: w.nextStamp, tick: w.now, refresh: true}
	w.nextStamp++
	w.latest[family] = grant.stamp
	return rmFlight{request: request, outcome: rmOutcomeDone, grant: modelSome(grant), spent: token.stamp}
}

// rmDropFlight: a flight's reply never reaches its caller: the grant it
// carried is nowhere.
func rmDropFlight(w *rmWorld, flight rmFlight) {
	if flight.outcome == rmOutcomeDone && flight.spent != 0 {
		w.lost |= rmBit(flight.spent)
	}
}

func (m rmLogin) release(w *rmWorld, r int) {
	if m.takesLock(r) {
		index := m.lockIndex(r)
		if w.locks[index] == (rmLock{kind: rmLockHeld, holder: uint8(r)}) {
			w.locks[index] = rmLock{}
		}
	}
}

// writeCanon stores a login the file's owner wrote, and notes what the write
// replaced.
func (m rmLogin) writeCanon(w *rmWorld, grant rmGrant, install bool) {
	if install && w.canon.ok && w.canon.v.stamp > grant.stamp {
		w.olderReplaced = true
	}
	if install && !grant.refresh {
		w.strippedAdopted = true
	}
	w.canon = modelSome(grant)
	w.checked = false
	// A new login is not the one that was refused.
	w.visible = false
}

// resetDaemon: a daemon's volatile state is gone: a crash, or a handoff's
// end.
func (m rmLogin) resetDaemon(w *rmWorld, d int, crashed bool) {
	rs := w.refreshers[d]
	switch rs.step.kind {
	case rmStepPersisting:
		w.lost |= rmBit(rs.step.token.stamp)
	case rmStepExchanging:
		// The request took effect; the reply goes nowhere.
		if at, found := w.flights.position(rmRequest{kind: rmReqExchange, r: uint8(d)}); found {
			rmDropFlight(w, w.flights.remove(at))
		}
	case rmStepIdle, rmStepWanting, rmStepLocked:
	}
	if !crashed && rs.step.admitted() &&
		(rs.step.kind == rmStepExchanging || rs.step.kind == rmStepPersisting) {
		w.handoffCancelled = true
	}
	index := m.lockIndex(d)
	if m.takesLock(d) && w.locks[index] == (rmLock{kind: rmLockHeld, holder: uint8(d)}) {
		if m.env.staleOnCrash {
			w.locks[index] = rmLock{kind: rmLockDead}
		} else {
			w.locks[index] = rmLock{}
		}
	}
	w.refreshers[d] = rmRefresher{armed: true}
	// What the task learned about refused tokens is in its memory only.
	w.refusedSeen[d] = 0
	if d < 2 {
		w.ownerRefused[d] = rmOptGrant{}
	}
	if d == 0 {
		w.checked = false
		// The coordinator's pass dies with the daemon, and so do the replies
		// it was waiting for.
		var kept rmFlights
		for _, flight := range w.flights.list() {
			switch flight.request.kind {
			case rmReqState, rmReqInstall, rmReqRead:
			case rmReqExchange, rmReqHarnessExchange:
				kept.push(flight)
			}
		}
		w.flights = kept
		// An adopt's hold of the profile's lock was released with the
		// refresher's above: one lock, one holder.
		w.sync = rmSync{}
	}
}

// ---- the model ------------------------------------------------------------

func (m rmLogin) InitStates() []rmState {
	if !(m.budget.crash > 0 && m.budget.workerCrash > 0 && m.budget.lost > 0) {
		panic("a scenario may not disable a fault: daemon crash, worker crash or lost reply")
	}
	var states []rmState
	for _, init := range m.init {
		var latest [2]uint8
		nextStamp := uint8(1)
		for _, grant := range []rmOptGrant{init.canon, init.copy} {
			if grant.ok {
				latest[grant.v.family] = max(latest[grant.v.family], grant.v.stamp)
				nextStamp = max(nextStamp, grant.v.stamp+1)
			}
		}
		refresher := rmRefresher{armed: true}
		world := rmWorld{
			canon:       init.canon,
			copy:        init.copy,
			latest:      latest,
			nextStamp:   nextStamp,
			workerAlive: true,
		}
		for i := range world.refreshers {
			world.refreshers[i] = refresher
		}
		if init.canon.ok {
			world.canonFloor = init.canon.v.stamp
		}
		states = append(states, rmState{world: world, budget: m.budget})
	}
	return states
}

func (m rmLogin) Actions(s rmState) []rmAction {
	var out []rmAction
	w := &s.world
	b := &s.budget
	if b.ticks > 0 && w.now/2 < rmMaxNow {
		out = append(out, rmAction{kind: rmActTick})
		if w.now%2 == 0 && m.env.nativePointMs() > 0 {
			out = append(out, rmAction{kind: rmActTickNative})
		}
	}
	for r := 0; r < rmRefreshers; r++ {
		if r != rmCLI && !m.daemonExists(r) {
			continue
		}
		rs := &w.refreshers[r]
		switch rs.step.kind {
		case rmStepIdle:
			if _, decision, ok := m.wantsRefresh(s, r); ok {
				switch {
				case decision == rmDecisionLock:
					out = append(out, rmAction{kind: rmActWake, n: r})
				// The check sits out a due login whose token it holds refused;
				// once seen, the witness stays set.
				case decision == rmDecisionRefused && !w.skippedRefused:
					out = append(out, rmAction{kind: rmActSkipRefused})
				case decision == rmDecisionDefer && m.mutant == rmMutantDeferralReportedAsSignIn:
					out = append(out, rmAction{kind: rmActWakeDeferred, n: r})
				}
			}
		case rmStepWanting:
			lockFree := !m.takesLock(r) || w.locks[m.lockIndex(r)].kind == rmLockFree
			if lockFree {
				out = append(out, rmAction{kind: rmActAcquire, n: r})
			}
		case rmStepLocked:
			out = append(out, rmAction{kind: rmActDecide, n: r})
			if b.serverErrors > 0 && r != rmCLI {
				out = append(out, rmAction{kind: rmActDecideTransient, n: r})
			}
		case rmStepExchanging:
			if b.cancels > 0 && r < 2 && !rs.cancelled {
				out = append(out, rmAction{kind: rmActCancel, n: r})
			}
			if m.mutant == rmMutantExchangeDeadline {
				if _, found := w.flights.position(rmRequest{kind: rmReqExchange, r: uint8(r)}); found {
					out = append(out, rmAction{kind: rmActExchangeDeadline, n: r})
				}
			}
		case rmStepPersisting:
			commitBlocked := m.commitOnly() && m.commitHeld(w)
			if commitBlocked {
				// The commit lock is held by an adopt that waits on another
				// process or a queue; past its bound the commit fails.
				if rmWaitsOnOthers(w.sync) {
					out = append(out, rmAction{kind: rmActCommitTimedOut, n: r})
				}
			} else {
				out = append(out, rmAction{kind: rmActPersist, n: r})
			}
		}
		if r == 0 && rs.step.kind == rmStepIdle &&
			w.ownerRefused[0].ok != w.expectedRecord() {
			due := false
			if w.canon.ok {
				due = m.decision(0, w.canon.v, RefreshAdmissionOpen, rmOptGrant{}, w.now, false,
					m.refusedFor(w, 0, false)) == rmDecisionLock
			}
			if !due {
				out = append(out, rmAction{kind: rmActCheck})
			}
		}
		if r == 0 && rs.step.kind == rmStepIdle && b.unreadable > 0 {
			out = append(out, rmAction{kind: rmActCheckUnreadable})
		}
		if r == 0 && b.logouts > 0 && w.canon.ok {
			out = append(out, rmAction{kind: rmActLogout})
		}
		if r == 0 {
			if _, _, ok := m.usageRead(s); ok {
				out = append(out, rmAction{kind: rmActWakeUsage})
			}
		}
		if r != rmCLI && b.handoffs > 0 && !rs.draining {
			out = append(out, rmAction{kind: rmActBeginHandoff, n: r})
		}
		if r != rmCLI && rs.draining &&
			(!rs.step.admitted() || m.mutant == rmMutantRenewalIgnoresAdmission) {
			out = append(out, rmAction{kind: rmActFinishHandoff, n: r})
		}
	}
	// The coordinator.
	switch w.sync.kind {
	case rmSyncIdle:
		if b.passes > 0 && w.workerAlive && !m.converged(w) {
			out = append(out, rmAction{kind: rmActSyncBegin})
		}
	case rmSyncKnown:
		switch m.syncAction(w.sync.seen, w.sync.copy) {
		case SyncActionNone:
			out = append(out, rmAction{kind: rmActSyncDecide})
		case SyncActionPush:
			if w.workerAlive {
				out = append(out, rmAction{kind: rmActSyncPush})
			}
		case SyncActionPull:
			if w.workerAlive {
				out = append(out, rmAction{kind: rmActSyncPull})
			}
		}
	case rmSyncPulled:
		if w.locks[m.lockIndex(0)].kind == rmLockFree {
			out = append(out, rmAction{kind: rmActAdopt})
		}
	case rmSyncQueued:
		out = append(out, rmAction{kind: rmActAdoptStage})
	case rmSyncStaging:
		out = append(out, rmAction{kind: rmActAdoptRun})
	case rmSyncSyncing:
		out = append(out, rmAction{kind: rmActAdoptSync})
	case rmSyncAdopting:
		out = append(out, rmAction{kind: rmActAdoptWrite})
	case rmSyncAsked, rmSyncPushing, rmSyncReading:
	}
	// The harness in the session.
	switch w.harness.kind {
	case rmHarnessIdle:
		if w.workerAlive && b.harnessSpends > 0 && w.copy.ok && w.copy.v.refresh &&
			m.nativeDue(w, w.copy.v) {
			out = append(out, rmAction{kind: rmActHarnessWake})
		}
	case rmHarnessPersisting:
		out = append(out, rmAction{kind: rmActHarnessPersist})
	case rmHarnessExchanging:
	}
	if b.logins > 0 && !(m.commitOnly() && m.commitHeld(w)) {
		out = append(out, rmAction{kind: rmActLogin})
	}
	// Environment.
	if b.crash > 0 {
		for d := 0; d < 2; d++ {
			if m.daemonExists(d) {
				out = append(out, rmAction{kind: rmActDaemonCrash, n: d})
			}
		}
	}
	if b.workerCrash > 0 && w.workerAlive {
		out = append(out, rmAction{kind: rmActWorkerCrash})
	}
	if !w.workerAlive {
		out = append(out, rmAction{kind: rmActWorkerRecover})
	}
	for index, lock := range w.locks {
		if lock.kind == rmLockDead {
			out = append(out, rmAction{kind: rmActBreakStale, n: index})
		}
	}
	for i := 0; i < int(w.flights.n); i++ {
		request := w.flights.items[i].request
		out = append(out, rmAction{kind: rmActDeliver, req: request})
		if b.lost > 0 {
			out = append(out, rmAction{kind: rmActLose, req: request})
		}
	}
	return out
}

func (m rmLogin) NextState(last rmState, action rmAction) (rmState, bool) {
	n := last
	w := &n.world
	b := &n.budget
	switch action.kind {
	case rmActTick:
		b.ticks--
		w.now = w.now/2*2 + 2
	case rmActTickNative:
		w.now++
	case rmActWake:
		r := action.n
		first, _, ok := m.wantsRefresh(last, r)
		if !ok {
			return last, false
		}
		if r == rmCLI {
			b.cli--
		}
		w.refreshers[r].cancelled = false
		w.refreshers[r].step = rmStep{kind: rmStepWanting, seen: first, at: w.now}
	case rmActCheck:
		m.checkEnded(w, 0)
	case rmActSkipRefused:
		w.skippedRefused = true
	case rmActLogout:
		b.logouts--
		w.canon = rmOptGrant{}
		w.visible = false
		w.checked = false
	case rmActCheckUnreadable:
		// The login was not read, so nothing is reconciled and the record
		// stands. It is not a check of the stored login.
		b.unreadable--
		if m.mutant == rmMutantUnreadableLoginClearsRecord {
			w.ownerRefused[0] = rmOptGrant{}
		}
	case rmActCancel:
		r := action.n
		if w.refreshers[r].step.kind != rmStepExchanging {
			return last, false
		}
		b.cancels--
		w.refreshers[r].cancelled = true
	case rmActWakeUsage:
		first, decision, ok := m.usageRead(last)
		if !ok {
			return last, false
		}
		b.usage--
		switch {
		case decision == rmDecisionLock:
			w.refreshers[0].cancelled = false
			w.refreshers[0].step = rmStep{kind: rmStepWanting, seen: first, at: w.now, usage: true}
		// The login read cannot serve the request, though its access token is
		// good.
		case decision == rmDecisionWait && m.env.expiryMs(first) > m.env.nowMs(w.now):
			w.usageFailedOnValidLogin = true
		case decision == rmDecisionRefused:
			w.skippedRefused = true
		}
	case rmActWakeDeferred:
		if _, _, ok := m.wantsRefresh(last, action.n); !ok {
			return last, false
		}
		w.visible = true
	case rmActAcquire:
		r := action.n
		step := w.refreshers[r].step
		if step.kind != rmStepWanting {
			return last, false
		}
		if m.takesLock(r) {
			index := m.lockIndex(r)
			if w.locks[index].kind != rmLockFree {
				return last, false
			}
			w.locks[index] = rmLock{kind: rmLockHeld, holder: uint8(r)}
		}
		w.refreshers[r].step = rmStep{kind: rmStepLocked, seen: step.seen, at: step.at, usage: step.usage}
	case rmActDecide:
		r := action.n
		step := w.refreshers[r].step
		if step.kind != rmStepLocked {
			return last, false
		}
		var reread rmOptGrant
		if m.mutant == rmMutantNoRereadUnderLock {
			reread = modelSome(step.seen)
		} else {
			reread = w.canon
		}
		// The reread login is judged when it was read.
		now := w.now
		if m.mutant == rmMutantStaleClock {
			now = step.at
		}
		decision := rmDecisionWait
		if reread.ok {
			decision = m.decision(r, step.seen, RefreshAdmissionOpen, reread, now, step.usage,
				m.refusedFor(w, r, step.usage))
		}
		if decision == rmDecisionExchange {
			if !reread.ok {
				return last, false
			}
			token := reread.v
			if step.usage {
				w.usageRenewed = true
			}
			if w.refusedSeen[r]&rmBit(token.stamp) != 0 {
				w.retriedRefused = true
			}
			// Refreshers that decided together may overshoot the budget by the
			// ones already waiting.
			if b.spends > 0 {
				b.spends--
			}
			spender := rmSpender{kind: 0, d: uint8(r)}
			if r == rmCLI {
				spender = rmSpender{kind: 1}
			}
			early := false
			if r == rmCLI {
				early = !m.daemonDue(w, token)
			} else {
				cli := w.refreshers[rmCLI].step
				if (cli.kind == rmStepExchanging && cli.early) ||
					(w.harness.kind == rmHarnessExchanging && w.harness.early) {
					w.nativeFirst = true
				}
			}
			flight := m.providerSpend(w, token, spender)
			w.flights.send(flight)
			w.refreshers[r].step = rmStep{kind: rmStepExchanging, token: token, early: early}
		} else {
			if step.usage && decision == rmDecisionWait && reread.ok &&
				m.env.expiryMs(reread.v) > m.env.nowMs(w.now) {
				w.usageFailedOnValidLogin = true
			}
			if decision == rmDecisionRefused {
				w.skippedRefused = true
			}
			if decision == rmDecisionReuse {
				w.reuseSkipped = true
				if reread.ok && m.daemonDue(w, reread.v) {
					w.reusedWhileDue = true
				}
			}
			m.release(w, r)
			w.refreshers[r].step = rmStep{}
			m.checkEnded(w, r)
		}
	case rmActDecideTransient:
		// The same decision as Decide; when it says exchange, the provider
		// answers a server error and nothing is spent.
		r := action.n
		step := w.refreshers[r].step
		if step.kind != rmStepLocked {
			return last, false
		}
		if !w.canon.ok {
			return last, false
		}
		reread := w.canon.v
		decision := m.decision(r, step.seen, RefreshAdmissionOpen, modelSome(reread), w.now, step.usage,
			m.refusedFor(w, r, step.usage))
		if decision != rmDecisionExchange {
			return last, false
		}
		b.serverErrors--
		if b.spends > 0 {
			b.spends--
		}
		w.flights.send(rmFlight{
			request: rmRequest{kind: rmReqExchange, r: uint8(r)},
			outcome: rmOutcomeFailed,
		})
		w.refreshers[r].step = rmStep{kind: rmStepExchanging, token: reread}
	case rmActPersist:
		r := action.n
		step := w.refreshers[r].step
		if step.kind != rmStepPersisting {
			return last, false
		}
		token, grant := step.token, step.new
		// Codex commits compare the stored login with the one the exchange
		// started from; the other harnesses write.
		compare := m.commitOnly()
		if compare && w.canon != modelSome(token) {
			w.lost |= rmBit(token.stamp)
		} else {
			m.writeCanon(w, grant, false)
			w.renewed = true
		}
		m.release(w, r)
		w.refreshers[r].step = rmStep{}
		m.checkEnded(w, r)
		if r != rmCLI {
			// The renewal task sleeps until the new login is due, and never
			// more than one tick.
			var state RenewalState = RenewalStateUnscheduled{}
			if m.env.hasRule {
				facts := m.env.facts(grant, rmMutantNone, nil)
				if dueAt, due := RefreshDueAt(m.env.rule, &facts); due {
					state = RenewalStateDue{AtMs: dueAt}
				}
			}
			_, wakes := RenewalWake(state, m.env.nowMs(w.now),
				time.Duration(m.env.tickMs)*time.Millisecond, time.Second)
			if m.mutant == rmMutantRenewalDropsSchedule {
				w.refreshers[r].armed = false
			} else {
				w.refreshers[r].armed = wakes
			}
		}
	case rmActExchangeDeadline:
		// The daemon gives up on a request the provider has answered.
		r := action.n
		at, found := w.flights.position(rmRequest{kind: rmReqExchange, r: uint8(r)})
		if !found {
			return last, false
		}
		flight := w.flights.remove(at)
		if flight.outcome == rmOutcomeDone {
			w.abandonedAfterSpend = true
		}
		rmDropFlight(w, flight)
		m.release(w, r)
		w.refreshers[r].step = rmStep{}
	case rmActCommitTimedOut:
		r := action.n
		step := w.refreshers[r].step
		if step.kind != rmStepPersisting {
			return last, false
		}
		// The new login is dropped; the profile holds the spent one.
		w.lost |= rmBit(step.token.stamp)
		w.commitTimedOut = true
		m.release(w, r)
		w.refreshers[r].step = rmStep{}
	case rmActBeginHandoff:
		b.handoffs--
		w.refreshers[action.n].draining = true
	case rmActFinishHandoff:
		m.resetDaemon(w, action.n, false)
	case rmActSyncBegin:
		b.passes--
		// The pass reads the profile's login, then asks the worker.
		seen := w.canon
		w.flights.send(rmFlight{
			request: rmRequest{kind: rmReqState},
			outcome: rmOutcomeDone,
			grant:   w.copy,
		})
		w.sync = rmSync{kind: rmSyncAsked, seen: seen}
	case rmActSyncDecide:
		if w.sync.kind != rmSyncKnown {
			return last, false
		}
		w.sync = rmSync{}
	case rmActSyncPush:
		if w.sync.kind != rmSyncKnown {
			return last, false
		}
		seenGrant := w.sync.seen
		if !seenGrant.ok {
			return last, false
		}
		incoming := m.copyOf(seenGrant.v)
		// The worker reads its copy again under its lock.
		var reread rmOptGrant
		if m.mutant == rmMutantInstallWithoutReread {
			reread = w.sync.copy
		} else {
			reread = w.copy
		}
		if m.replaces(InstallPolicySessionCopy, reread, incoming) {
			if w.copy.ok && w.copy.v.stamp > incoming.stamp {
				w.olderReplaced = true
			}
			w.copy = modelSome(incoming)
			w.installed = true
		}
		w.flights.send(rmFlight{
			request: rmRequest{kind: rmReqInstall},
			outcome: rmOutcomeDone,
			grant:   w.copy,
		})
		w.sync = rmSync{kind: rmSyncPushing}
	case rmActSyncPull:
		if w.sync.kind != rmSyncKnown {
			return last, false
		}
		seen := w.sync.seen
		w.flights.send(rmFlight{
			request: rmRequest{kind: rmReqRead},
			outcome: rmOutcomeDone,
			grant:   w.copy,
		})
		w.sync = rmSync{kind: rmSyncReading, seen: seen}
	case rmActAdopt:
		if w.sync.kind != rmSyncPulled {
			return last, false
		}
		index := m.lockIndex(0)
		if w.locks[index].kind != rmLockFree {
			return last, false
		}
		w.locks[index] = rmLock{kind: rmLockHeld}
		w.sync.kind = rmSyncQueued
	case rmActAdoptStage:
		if w.sync.kind != rmSyncQueued {
			return last, false
		}
		w.sync.kind = rmSyncStaging
	case rmActAdoptRun:
		if w.sync.kind != rmSyncStaging {
			return last, false
		}
		current := w.canon
		if m.mutant == rmMutantInstallWithoutReread {
			current = w.sync.seen
		}
		incoming := w.sync.incoming
		if m.adoptReplaces(current, incoming) {
			w.sync = rmSync{kind: rmSyncAdopting, incoming: incoming}
		} else {
			w.locks[m.lockIndex(0)] = rmLock{}
			w.sync = rmSync{}
		}
	case rmActAdoptWrite:
		if w.sync.kind != rmSyncAdopting {
			return last, false
		}
		m.writeCanon(w, w.sync.incoming, true)
		w.adopted = true
		w.sync = rmSync{kind: rmSyncSyncing}
	case rmActAdoptSync:
		if w.sync.kind != rmSyncSyncing {
			return last, false
		}
		index := m.lockIndex(0)
		if w.locks[index] == (rmLock{kind: rmLockHeld}) {
			w.locks[index] = rmLock{}
		}
		w.sync = rmSync{}
	case rmActHarnessWake:
		if !w.copy.ok {
			return last, false
		}
		token := w.copy.v
		b.harnessSpends--
		flight := m.providerSpend(w, token, rmSpender{kind: 2})
		w.flights.send(flight)
		w.harness = rmHarness{kind: rmHarnessExchanging, token: token, early: !m.daemonDue(w, token)}
	case rmActHarnessPersist:
		if w.harness.kind != rmHarnessPersisting {
			return last, false
		}
		w.copy = modelSome(w.harness.new)
		w.harness = rmHarness{}
	case rmActLogin:
		b.logins--
		grant := rmGrant{family: 1, stamp: w.nextStamp, tick: w.now, refresh: !m.accessOnlyLogin}
		w.nextStamp++
		w.latest[1] = grant.stamp
		w.revoked[1] = false
		w.canon = modelSome(grant)
		w.canonFloor = grant.stamp
		w.checked = false
		w.signedFamily = 1
		if m.mutant != rmMutantNoticeSurvivesLogin {
			w.visible = false
		}
	case rmActDaemonCrash:
		b.crash--
		w.firedDaemonCrash = true
		m.resetDaemon(w, action.n, true)
	case rmActWorkerCrash:
		b.workerCrash--
		w.firedWorkerCrash = true
		w.workerAlive = false
		if w.harness.kind == rmHarnessPersisting {
			w.lost |= rmBit(w.harness.token.stamp)
		}
		w.harness = rmHarness{}
		// Replies from the worker, and its exchange, are cut.
		var kept rmFlights
		for _, flight := range w.flights.list() {
			switch flight.request.kind {
			case rmReqState, rmReqInstall, rmReqRead, rmReqHarnessExchange:
				rmDropFlight(w, flight)
			case rmReqExchange:
				kept.push(flight)
			}
		}
		w.flights = kept
		// The coordinator hears the connection fail.
		switch w.sync.kind {
		case rmSyncAsked, rmSyncPushing, rmSyncReading, rmSyncKnown:
			w.sync = rmSync{}
		case rmSyncIdle, rmSyncPulled, rmSyncQueued, rmSyncStaging, rmSyncAdopting, rmSyncSyncing:
		}
	case rmActWorkerRecover:
		w.workerAlive = true
	case rmActBreakStale:
		w.locks[action.n] = rmLock{}
		w.staleBroken = true
	case rmActDeliver:
		at, found := w.flights.position(action.req)
		if !found {
			return last, false
		}
		flight := w.flights.remove(at)
		m.complete(w, flight, true)
	case rmActLose:
		at, found := w.flights.position(action.req)
		if !found {
			return last, false
		}
		flight := w.flights.remove(at)
		b.lost--
		w.lostReplies |= rmLostBit(flight.request, flight.outcome)
		rmDropFlight(w, flight)
		m.complete(w, flight, false)
	}
	// A pass that a fault cut short does not count against the budget: the
	// next pass tries again, and the faults are budgeted.
	faulted := action.kind == rmActDaemonCrash || action.kind == rmActWorkerCrash || action.kind == rmActLose
	if faulted && last.world.sync.kind != rmSyncIdle && n.world.sync.kind == rmSyncIdle {
		n.budget.passes++
	}
	if n == last {
		return last, false
	}
	return n, true
}

// complete is what a caller does with a reply: it arrives or is lost.
func (m rmLogin) complete(w *rmWorld, flight rmFlight, delivered bool) {
	switch flight.request.kind {
	case rmReqExchange:
		r := int(flight.request.r)
		step := w.refreshers[r].step
		if step.kind != rmStepExchanging {
			return
		}
		token := step.token
		if !delivered {
			// The reply was lost: the daemon sees an error, lets go of the
			// lock, and tries again at the next wake.
			m.release(w, r)
			w.refreshers[r].step = rmStep{}
			m.checkEnded(w, r)
			return
		}
		switch flight.outcome {
		case rmOutcomeDone:
			if !flight.grant.ok {
				panic("an exchange returns a grant")
			}
			w.refreshers[r].step = rmStep{kind: rmStepPersisting, token: token, new: flight.grant.v}
		case rmOutcomeRefused:
			if r != rmCLI {
				// The notice follows the stored login: a refusal of a login the
				// person has since replaced is stale.
				w.visible = !w.canon.ok || !rmValid(w, w.canon.v)
				w.refusedSeen[r] |= rmBit(token.stamp)
				// The owner records it, for every path.
				dropped := w.refreshers[r].cancelled && m.mutant == rmMutantCancellationDropsRecord
				if r < 2 && !dropped {
					w.ownerRefused[r] = modelSome(token)
				}
			}
			m.release(w, r)
			w.refreshers[r].step = rmStep{}
			m.checkEnded(w, r)
		case rmOutcomeFailed:
			// A server error spent nothing: the next check tries the same
			// token again.
			if r != rmCLI && m.mutant == rmMutantServerErrorStopsRenewal && r < 2 {
				w.ownerRefused[r] = modelSome(token)
				w.visible = true
			}
			m.release(w, r)
			w.refreshers[r].step = rmStep{}
			m.checkEnded(w, r)
		}
	case rmReqHarnessExchange:
		if w.harness.kind != rmHarnessExchanging {
			return
		}
		token := w.harness.token
		if delivered && flight.outcome == rmOutcomeDone {
			if !flight.grant.ok {
				panic("an exchange returns a grant")
			}
			w.harness = rmHarness{kind: rmHarnessPersisting, token: token, new: flight.grant.v}
		} else {
			w.harness = rmHarness{}
		}
	case rmReqState:
		if w.sync.kind != rmSyncAsked {
			return
		}
		if delivered {
			w.sync = rmSync{kind: rmSyncKnown, seen: w.sync.seen, copy: flight.grant}
		} else {
			w.sync = rmSync{}
		}
	case rmReqInstall:
		if w.sync.kind == rmSyncPushing {
			w.sync = rmSync{}
		}
	case rmReqRead:
		if w.sync.kind != rmSyncReading {
			return
		}
		if delivered && flight.grant.ok {
			w.sync = rmSync{kind: rmSyncPulled, incoming: flight.grant.v, seen: w.sync.seen}
		} else {
			w.sync = rmSync{}
		}
	}
}

// rmLostBit is one bit per request kind and outcome, set when a reply of that
// kind is lost on the way to its caller.
func rmLostBit(request rmRequest, outcome rmOutcome) uint16 {
	var kind uint16
	switch request.kind {
	case rmReqExchange:
		kind = 0
	case rmReqHarnessExchange:
		kind = 1
	case rmReqState:
		kind = 2
	case rmReqInstall:
		kind = 3
	case rmReqRead:
		kind = 4
	}
	var offset uint16
	switch outcome {
	case rmOutcomeDone:
		offset = 0
	case rmOutcomeRefused:
		offset = 5
	case rmOutcomeFailed:
		offset = 10
	}
	return 1 << (kind + offset)
}

func (s rmState) Clone() rmState { return s }
func (s rmState) Key() string {
	var b strings.Builder
	b.Grow(2048)
	var scratch [24]byte
	buf := scratch[:0]
	number := func(n int64) { buf = strconv.AppendInt(buf[:0], n, 10); b.Write(buf); b.WriteByte(44) }
	flag := func(v bool) {
		if v {
			b.WriteByte(49)
		} else {
			b.WriteByte(48)
		}
		b.WriteByte(44)
	}
	b.WriteString("canon=")
	number(int64(s.world.canon.v.family))
	number(int64(s.world.canon.v.stamp))
	number(int64(s.world.canon.v.tick))
	flag(s.world.canon.v.refresh)
	flag(s.world.canon.ok)
	b.WriteByte(10)
	b.WriteString("copy=")
	number(int64(s.world.copy.v.family))
	number(int64(s.world.copy.v.stamp))
	number(int64(s.world.copy.v.tick))
	flag(s.world.copy.v.refresh)
	flag(s.world.copy.ok)
	b.WriteByte(10)
	b.WriteString("latest[0]=")
	number(int64(s.world.latest[0]))
	b.WriteByte(10)
	b.WriteString("latest[1]=")
	number(int64(s.world.latest[1]))
	b.WriteByte(10)
	b.WriteString("revoked[0]=")
	flag(s.world.revoked[0])
	b.WriteByte(10)
	b.WriteString("revoked[1]=")
	flag(s.world.revoked[1])
	b.WriteByte(10)
	b.WriteString("nextStamp=")
	number(int64(s.world.nextStamp))
	b.WriteByte(10)
	b.WriteString("now=")
	number(int64(s.world.now))
	b.WriteByte(10)
	b.WriteString("locks[0]=")
	number(int64(s.world.locks[0].kind))
	number(int64(s.world.locks[0].holder))
	b.WriteByte(10)
	b.WriteString("locks[1]=")
	number(int64(s.world.locks[1].kind))
	number(int64(s.world.locks[1].holder))
	b.WriteByte(10)
	b.WriteString("refreshers[0]=")
	number(int64(s.world.refreshers[0].step.kind))
	number(int64(s.world.refreshers[0].step.seen.family))
	number(int64(s.world.refreshers[0].step.seen.stamp))
	number(int64(s.world.refreshers[0].step.seen.tick))
	flag(s.world.refreshers[0].step.seen.refresh)
	number(int64(s.world.refreshers[0].step.at))
	flag(s.world.refreshers[0].step.usage)
	number(int64(s.world.refreshers[0].step.token.family))
	number(int64(s.world.refreshers[0].step.token.stamp))
	number(int64(s.world.refreshers[0].step.token.tick))
	flag(s.world.refreshers[0].step.token.refresh)
	number(int64(s.world.refreshers[0].step.new.family))
	number(int64(s.world.refreshers[0].step.new.stamp))
	number(int64(s.world.refreshers[0].step.new.tick))
	flag(s.world.refreshers[0].step.new.refresh)
	flag(s.world.refreshers[0].step.early)
	flag(s.world.refreshers[0].armed)
	flag(s.world.refreshers[0].draining)
	flag(s.world.refreshers[0].cancelled)
	b.WriteByte(10)
	b.WriteString("refreshers[1]=")
	number(int64(s.world.refreshers[1].step.kind))
	number(int64(s.world.refreshers[1].step.seen.family))
	number(int64(s.world.refreshers[1].step.seen.stamp))
	number(int64(s.world.refreshers[1].step.seen.tick))
	flag(s.world.refreshers[1].step.seen.refresh)
	number(int64(s.world.refreshers[1].step.at))
	flag(s.world.refreshers[1].step.usage)
	number(int64(s.world.refreshers[1].step.token.family))
	number(int64(s.world.refreshers[1].step.token.stamp))
	number(int64(s.world.refreshers[1].step.token.tick))
	flag(s.world.refreshers[1].step.token.refresh)
	number(int64(s.world.refreshers[1].step.new.family))
	number(int64(s.world.refreshers[1].step.new.stamp))
	number(int64(s.world.refreshers[1].step.new.tick))
	flag(s.world.refreshers[1].step.new.refresh)
	flag(s.world.refreshers[1].step.early)
	flag(s.world.refreshers[1].armed)
	flag(s.world.refreshers[1].draining)
	flag(s.world.refreshers[1].cancelled)
	b.WriteByte(10)
	b.WriteString("refreshers[2]=")
	number(int64(s.world.refreshers[2].step.kind))
	number(int64(s.world.refreshers[2].step.seen.family))
	number(int64(s.world.refreshers[2].step.seen.stamp))
	number(int64(s.world.refreshers[2].step.seen.tick))
	flag(s.world.refreshers[2].step.seen.refresh)
	number(int64(s.world.refreshers[2].step.at))
	flag(s.world.refreshers[2].step.usage)
	number(int64(s.world.refreshers[2].step.token.family))
	number(int64(s.world.refreshers[2].step.token.stamp))
	number(int64(s.world.refreshers[2].step.token.tick))
	flag(s.world.refreshers[2].step.token.refresh)
	number(int64(s.world.refreshers[2].step.new.family))
	number(int64(s.world.refreshers[2].step.new.stamp))
	number(int64(s.world.refreshers[2].step.new.tick))
	flag(s.world.refreshers[2].step.new.refresh)
	flag(s.world.refreshers[2].step.early)
	flag(s.world.refreshers[2].armed)
	flag(s.world.refreshers[2].draining)
	flag(s.world.refreshers[2].cancelled)
	b.WriteByte(10)
	b.WriteString("sync=")
	number(int64(s.world.sync.kind))
	number(int64(s.world.sync.seen.v.family))
	number(int64(s.world.sync.seen.v.stamp))
	number(int64(s.world.sync.seen.v.tick))
	flag(s.world.sync.seen.v.refresh)
	flag(s.world.sync.seen.ok)
	number(int64(s.world.sync.copy.v.family))
	number(int64(s.world.sync.copy.v.stamp))
	number(int64(s.world.sync.copy.v.tick))
	flag(s.world.sync.copy.v.refresh)
	flag(s.world.sync.copy.ok)
	number(int64(s.world.sync.incoming.family))
	number(int64(s.world.sync.incoming.stamp))
	number(int64(s.world.sync.incoming.tick))
	flag(s.world.sync.incoming.refresh)
	b.WriteByte(10)
	b.WriteString("harness=")
	number(int64(s.world.harness.kind))
	number(int64(s.world.harness.token.family))
	number(int64(s.world.harness.token.stamp))
	number(int64(s.world.harness.token.tick))
	flag(s.world.harness.token.refresh)
	number(int64(s.world.harness.new.family))
	number(int64(s.world.harness.new.stamp))
	number(int64(s.world.harness.new.tick))
	flag(s.world.harness.new.refresh)
	flag(s.world.harness.early)
	b.WriteByte(10)
	b.WriteString("workerAlive=")
	flag(s.world.workerAlive)
	b.WriteByte(10)
	b.WriteString("flights=")
	number(int64(s.world.flights.n))
	number(int64(s.world.flights.items[0].request.kind))
	number(int64(s.world.flights.items[0].request.r))
	number(int64(s.world.flights.items[0].outcome))
	number(int64(s.world.flights.items[0].grant.v.family))
	number(int64(s.world.flights.items[0].grant.v.stamp))
	number(int64(s.world.flights.items[0].grant.v.tick))
	flag(s.world.flights.items[0].grant.v.refresh)
	flag(s.world.flights.items[0].grant.ok)
	number(int64(s.world.flights.items[0].spent))
	number(int64(s.world.flights.items[1].request.kind))
	number(int64(s.world.flights.items[1].request.r))
	number(int64(s.world.flights.items[1].outcome))
	number(int64(s.world.flights.items[1].grant.v.family))
	number(int64(s.world.flights.items[1].grant.v.stamp))
	number(int64(s.world.flights.items[1].grant.v.tick))
	flag(s.world.flights.items[1].grant.v.refresh)
	flag(s.world.flights.items[1].grant.ok)
	number(int64(s.world.flights.items[1].spent))
	number(int64(s.world.flights.items[2].request.kind))
	number(int64(s.world.flights.items[2].request.r))
	number(int64(s.world.flights.items[2].outcome))
	number(int64(s.world.flights.items[2].grant.v.family))
	number(int64(s.world.flights.items[2].grant.v.stamp))
	number(int64(s.world.flights.items[2].grant.v.tick))
	flag(s.world.flights.items[2].grant.v.refresh)
	flag(s.world.flights.items[2].grant.ok)
	number(int64(s.world.flights.items[2].spent))
	number(int64(s.world.flights.items[3].request.kind))
	number(int64(s.world.flights.items[3].request.r))
	number(int64(s.world.flights.items[3].outcome))
	number(int64(s.world.flights.items[3].grant.v.family))
	number(int64(s.world.flights.items[3].grant.v.stamp))
	number(int64(s.world.flights.items[3].grant.v.tick))
	flag(s.world.flights.items[3].grant.v.refresh)
	flag(s.world.flights.items[3].grant.ok)
	number(int64(s.world.flights.items[3].spent))
	number(int64(s.world.flights.items[4].request.kind))
	number(int64(s.world.flights.items[4].request.r))
	number(int64(s.world.flights.items[4].outcome))
	number(int64(s.world.flights.items[4].grant.v.family))
	number(int64(s.world.flights.items[4].grant.v.stamp))
	number(int64(s.world.flights.items[4].grant.v.tick))
	flag(s.world.flights.items[4].grant.v.refresh)
	flag(s.world.flights.items[4].grant.ok)
	number(int64(s.world.flights.items[4].spent))
	number(int64(s.world.flights.items[5].request.kind))
	number(int64(s.world.flights.items[5].request.r))
	number(int64(s.world.flights.items[5].outcome))
	number(int64(s.world.flights.items[5].grant.v.family))
	number(int64(s.world.flights.items[5].grant.v.stamp))
	number(int64(s.world.flights.items[5].grant.v.tick))
	flag(s.world.flights.items[5].grant.v.refresh)
	flag(s.world.flights.items[5].grant.ok)
	number(int64(s.world.flights.items[5].spent))
	number(int64(s.world.flights.items[6].request.kind))
	number(int64(s.world.flights.items[6].request.r))
	number(int64(s.world.flights.items[6].outcome))
	number(int64(s.world.flights.items[6].grant.v.family))
	number(int64(s.world.flights.items[6].grant.v.stamp))
	number(int64(s.world.flights.items[6].grant.v.tick))
	flag(s.world.flights.items[6].grant.v.refresh)
	flag(s.world.flights.items[6].grant.ok)
	number(int64(s.world.flights.items[6].spent))
	number(int64(s.world.flights.items[7].request.kind))
	number(int64(s.world.flights.items[7].request.r))
	number(int64(s.world.flights.items[7].outcome))
	number(int64(s.world.flights.items[7].grant.v.family))
	number(int64(s.world.flights.items[7].grant.v.stamp))
	number(int64(s.world.flights.items[7].grant.v.tick))
	flag(s.world.flights.items[7].grant.v.refresh)
	flag(s.world.flights.items[7].grant.ok)
	number(int64(s.world.flights.items[7].spent))
	b.WriteByte(10)
	b.WriteString("visible=")
	flag(s.world.visible)
	b.WriteByte(10)
	b.WriteString("signedFamily=")
	number(int64(s.world.signedFamily))
	b.WriteByte(10)
	b.WriteString("canonFloor=")
	number(int64(s.world.canonFloor))
	b.WriteByte(10)
	b.WriteString("lost=")
	number(int64(s.world.lost))
	b.WriteByte(10)
	b.WriteString("spent=")
	number(int64(s.world.spent))
	b.WriteByte(10)
	b.WriteString("outsider=")
	number(int64(s.world.outsider))
	b.WriteByte(10)
	b.WriteString("reuseUnexplained=")
	flag(s.world.reuseUnexplained)
	b.WriteByte(10)
	b.WriteString("olderReplaced=")
	flag(s.world.olderReplaced)
	b.WriteByte(10)
	b.WriteString("strippedAdopted=")
	flag(s.world.strippedAdopted)
	b.WriteByte(10)
	b.WriteString("abandonedAfterSpend=")
	flag(s.world.abandonedAfterSpend)
	b.WriteByte(10)
	b.WriteString("handoffCancelled=")
	flag(s.world.handoffCancelled)
	b.WriteByte(10)
	b.WriteString("firedDaemonCrash=")
	flag(s.world.firedDaemonCrash)
	b.WriteByte(10)
	b.WriteString("firedWorkerCrash=")
	flag(s.world.firedWorkerCrash)
	b.WriteByte(10)
	b.WriteString("lostReplies=")
	number(int64(s.world.lostReplies))
	b.WriteByte(10)
	b.WriteString("reuseSkipped=")
	flag(s.world.reuseSkipped)
	b.WriteByte(10)
	b.WriteString("reusedWhileDue=")
	flag(s.world.reusedWhileDue)
	b.WriteByte(10)
	b.WriteString("usageFailedOnValidLogin=")
	flag(s.world.usageFailedOnValidLogin)
	b.WriteByte(10)
	b.WriteString("checked=")
	flag(s.world.checked)
	b.WriteByte(10)
	b.WriteString("usageRenewed=")
	flag(s.world.usageRenewed)
	b.WriteByte(10)
	b.WriteString("nativeFirst=")
	flag(s.world.nativeFirst)
	b.WriteByte(10)
	b.WriteString("refusedSeen[0]=")
	number(int64(s.world.refusedSeen[0]))
	b.WriteByte(10)
	b.WriteString("refusedSeen[1]=")
	number(int64(s.world.refusedSeen[1]))
	b.WriteByte(10)
	b.WriteString("refusedSeen[2]=")
	number(int64(s.world.refusedSeen[2]))
	b.WriteByte(10)
	b.WriteString("ownerRefused[0]=")
	number(int64(s.world.ownerRefused[0].v.family))
	number(int64(s.world.ownerRefused[0].v.stamp))
	number(int64(s.world.ownerRefused[0].v.tick))
	flag(s.world.ownerRefused[0].v.refresh)
	flag(s.world.ownerRefused[0].ok)
	b.WriteByte(10)
	b.WriteString("ownerRefused[1]=")
	number(int64(s.world.ownerRefused[1].v.family))
	number(int64(s.world.ownerRefused[1].v.stamp))
	number(int64(s.world.ownerRefused[1].v.tick))
	flag(s.world.ownerRefused[1].v.refresh)
	flag(s.world.ownerRefused[1].ok)
	b.WriteByte(10)
	b.WriteString("retriedRefused=")
	flag(s.world.retriedRefused)
	b.WriteByte(10)
	b.WriteString("skippedRefused=")
	flag(s.world.skippedRefused)
	b.WriteByte(10)
	b.WriteString("renewed=")
	flag(s.world.renewed)
	b.WriteByte(10)
	b.WriteString("adopted=")
	flag(s.world.adopted)
	b.WriteByte(10)
	b.WriteString("installed=")
	flag(s.world.installed)
	b.WriteByte(10)
	b.WriteString("staleBroken=")
	flag(s.world.staleBroken)
	b.WriteByte(10)
	b.WriteString("commitTimedOut=")
	flag(s.world.commitTimedOut)
	b.WriteByte(10)
	b.WriteString("budget=")
	number(int64(s.budget.crash))
	number(int64(s.budget.workerCrash))
	number(int64(s.budget.lost))
	number(int64(s.budget.spends))
	number(int64(s.budget.harnessSpends))
	number(int64(s.budget.ticks))
	number(int64(s.budget.passes))
	number(int64(s.budget.logins))
	number(int64(s.budget.cli))
	number(int64(s.budget.handoffs))
	number(int64(s.budget.usage))
	number(int64(s.budget.serverErrors))
	number(int64(s.budget.cancels))
	number(int64(s.budget.logouts))
	number(int64(s.budget.unreadable))
	b.WriteByte(10)
	return b.String()
}

// ---- properties ------------------------------------------------------------

// rmKnownDefectProperties are the properties production does not satisfy,
// each with a known-defect test.
var rmKnownDefectProperties = []string{
	"refused_refresh_token_is_not_retried",
	"refresh_token_spent_once",
	"canonical_stays_on_the_signed_in_account",
	"canonical_never_regresses",
	"older_copy_never_replaces_newer",
}

// rmValid is the grant the provider will still honour.
func rmValid(w *rmWorld, grant rmGrant) bool {
	family := grant.family
	return !w.revoked[family] && w.latest[family] == grant.stamp
}

type rmProperty struct {
	Name        string
	Expectation int
	Condition   func(rmState) bool
}

const (
	rmAlways = iota
	rmSometimes
)

func rmInvariant(name string, fn func(rmState) bool) rmProperty {
	return rmProperty{name, rmAlways, fn}
}
func rmReachable(name string, fn func(rmState) bool) rmProperty {
	return rmProperty{name, rmSometimes, fn}
}

func rmProperties(m rmLogin) []rmProperty {
	lostReply := func(name string, request rmRequest, outcome rmOutcome) rmProperty {
		return rmReachable(name, func(s rmState) bool {
			return s.world.lostReplies&rmLostBit(request, outcome) != 0
		})
	}
	return []rmProperty{
		// G1-1, G1-5, G1-6: nobody spends a refresh token twice.
		rmInvariant("refresh_token_spent_once", func(s rmState) bool {
			return !s.world.reuseUnexplained
		}),
		// G2-1: the stored login never moves back, except by an explicit
		// login.
		rmInvariant("canonical_never_regresses", func(s rmState) bool {
			return !s.world.canon.ok || s.world.canon.v.stamp >= s.world.canonFloor
		}),
		// G2-1: an install never puts an older grant over a newer one.
		rmInvariant("older_copy_never_replaces_newer", func(s rmState) bool {
			return !s.world.olderReplaced
		}),
		// G2-4: a copy that cannot refresh never becomes the host's login.
		rmInvariant("stripped_copy_never_replaces_canonical", func(s rmState) bool {
			return !s.world.strippedAdopted
		}),
		// G1-11: a daemon's handoff never cuts a renewal that has spent the
		// token.
		rmInvariant("handoff_does_not_cancel_an_exchange", func(s rmState) bool {
			return !s.world.handoffCancelled
		}),
		// G1-12: nothing abandons an exchange after its spend.
		rmInvariant("spent_grant_is_never_abandoned", func(s rmState) bool {
			return !s.world.abandonedAfterSpend
		}),
		// G1-8: a copy that cannot refresh keeps its profile renewed.
		rmInvariant("live_stripped_copy_has_a_renewer", func(s rmState) bool {
			return !(s.world.copy.ok && !s.world.copy.v.refresh) || m.renewer(true)
		}),
		// G1-4, G1-8, G1-9, G1-10: a login due is renewed, or the person is
		// told.
		rmInvariant("login_is_renewed_or_reported", func(s rmState) bool {
			if !m.quiescent(s) || s.budget.spends == 0 {
				return true
			}
			if !s.world.canon.ok {
				return true
			}
			if s.world.visible {
				return true
			}
			return rmValid(&s.world, s.world.canon.v) && !m.daemonDue(&s.world, s.world.canon.v)
		}),
		// A login handed back as another process's renewal is not due when it
		// is read: the decision is made at the time of the read.
		rmInvariant("reuse_never_hands_back_a_due_login", func(s rmState) bool {
			return !s.world.reusedWhileDue
		}),
		// A refresh token the provider refused for good is not sent again by
		// the task that saw it refused.
		rmInvariant("refused_refresh_token_is_not_retried", func(s rmState) bool {
			return !s.world.retriedRefused
		}),
		// The sign-in notice follows the login: it stands while the stored
		// login is one the provider refused, and not after the login changed.
		rmInvariant("sign_in_notice_matches_the_login", func(s rmState) bool {
			return !s.world.visible || !s.world.canon.ok || !rmValid(&s.world, s.world.canon.v)
		}),
		// The slot's refusal record follows the stored login, and nothing
		// else: once a check has run since the stored login last changed,
		// whatever it found, the record holds exactly while the stored
		// login's refresh token is the one the provider refused.
		rmInvariant("refusal_record_follows_the_stored_login", func(s rmState) bool {
			return !s.world.checked || s.world.ownerRefused[0].ok == s.world.expectedRecord()
		}),
		// A usage query that waited for the lock uses a valid replacement
		// login, whether or not it carries a refresh token.
		rmInvariant("usage_uses_a_valid_replacement", func(s rmState) bool {
			return !s.world.usageFailedOnValidLogin
		}),
		// A sign-in is asked for only after the provider refused the login.
		rmInvariant("sign_in_only_after_the_provider_refused", func(s rmState) bool {
			return !s.world.visible || s.world.revoked[0] || s.world.revoked[1]
		}),
		// G2-3: a grant only a session holds reaches the host's login.
		rmInvariant("live_grant_reaches_canonical", func(s rmState) bool {
			if !m.quiescent(s) {
				return true
			}
			if !s.world.copy.ok || !s.world.canon.ok {
				return true
			}
			copy, canon := s.world.copy.v, s.world.canon.v
			return !(copy.refresh && rmValid(&s.world, copy) && canon.stamp < copy.stamp)
		}),
		// The login the person signed in with stays the profile's login.
		rmInvariant("canonical_stays_on_the_signed_in_account", func(s rmState) bool {
			return !s.world.canon.ok || s.world.canon.v.family == s.world.signedFamily
		}),
		// The commit-lock hold covers one read, comparison and rename: no I/O
		// to another process, no wait in a queue, no flush to disk.
		rmInvariant("commit_lock_is_never_held_across_io", func(s rmState) bool {
			return !(m.commitHeld(&s.world) && rmWaitsOnOthers(s.world.sync))
		}),
		// Witnesses.
		rmReachable("daemon_crash_fired", func(s rmState) bool { return s.world.firedDaemonCrash }),
		rmReachable("worker_crash_fired", func(s rmState) bool { return s.world.firedWorkerCrash }),
		lostReply("reply_lost_exchange", rmRequest{kind: rmReqExchange}, rmOutcomeDone),
		lostReply("refusal_lost_exchange", rmRequest{kind: rmReqExchange}, rmOutcomeRefused),
		lostReply("reply_lost_harness_exchange", rmRequest{kind: rmReqHarnessExchange}, rmOutcomeDone),
		lostReply("reply_lost_state", rmRequest{kind: rmReqState}, rmOutcomeDone),
		lostReply("reply_lost_install", rmRequest{kind: rmReqInstall}, rmOutcomeDone),
		lostReply("reply_lost_read", rmRequest{kind: rmReqRead}, rmOutcomeDone),
		rmReachable("exchange_renews", func(s rmState) bool { return s.world.renewed }),
		rmReachable("reuse_skips_exchange", func(s rmState) bool { return s.world.reuseSkipped }),
		rmReachable("copy_installed", func(s rmState) bool { return s.world.installed }),
		rmReachable("copy_adopted", func(s rmState) bool { return s.world.adopted }),
		rmReachable("stale_lock_broken", func(s rmState) bool { return s.world.staleBroken }),
		rmReachable("grant_lost_then_sign_in", func(s rmState) bool {
			return s.world.visible && s.world.lost != 0
		}),
		// A usage query renewed the login through the owner.
		rmReachable("usage_query_renews", func(s rmState) bool { return s.world.usageRenewed }),
		// The renewal owner sat out a due login whose refresh token it saw
		// refused: a later decision returned Refused, so the retry is skipped,
		// not merely absent.
		rmReachable("refused_token_is_skipped", func(s rmState) bool { return s.world.skippedRefused }),
		rmReachable("commit_times_out", func(s rmState) bool { return s.world.commitTimedOut }),
		// A native exchange begun before the daemon's rule held its login due
		// is still in flight when the daemon begins its own.
		rmReachable("native_exchange_in_flight_when_daemon_spends", func(s rmState) bool {
			return s.world.nativeFirst
		}),
	}
}

// faultWitnesses are the fault witnesses this scenario must reach, derived
// from what it can do: both crashes, and a lost reply for each kind of
// request it can send. Adding an action to a scenario's budget adds its
// witnesses.
func (m rmLogin) faultWitnesses() []string {
	b := &m.budget
	witnesses := []string{"daemon_crash_fired", "worker_crash_fired"}
	refreshes := b.spends > 0 && b.ticks > 0 && m.renewer(true) && m.env.hasRule
	if refreshes {
		witnesses = append(witnesses, "reply_lost_exchange")
		// A spend whose result was lost leaves a refresh token the next spend
		// finds spent: the provider refuses it, and the refusal too can be
		// lost.
		if b.spends > 1 {
			witnesses = append(witnesses, "refusal_lost_exchange")
		}
	}
	// A pass asks the worker for its snapshot. It pushes when the host's login
	// is newer than the copy, and pulls when the copy is newer.
	copyRefreshes := false
	copyAhead := false
	for _, init := range m.init {
		if b.harnessSpends > 0 && b.ticks > 0 && init.copy.ok && init.copy.v.refresh {
			copyRefreshes = true
		}
		if init.copy.ok && (!init.canon.ok || init.copy.v.stamp > init.canon.v.stamp) {
			copyAhead = true
		}
	}
	if b.passes > 0 {
		witnesses = append(witnesses, "reply_lost_state")
		if refreshes || b.logins > 0 {
			witnesses = append(witnesses, "reply_lost_install")
		}
		if copyRefreshes || copyAhead {
			witnesses = append(witnesses, "reply_lost_read")
		}
	}
	if copyRefreshes {
		witnesses = append(witnesses, "reply_lost_harness_exchange")
	}
	return witnesses
}

// ---- tests -----------------------------------------------------------------

type rmActor struct{ model rmLogin }

func (a rmActor) Name() string { return "login" }
func (a rmActor) Moves(s rmState) iter.Seq2[string, rmState] {
	return func(yield func(string, rmState) bool) {
		for _, action := range a.model.Actions(s) {
			if next, ok := a.model.NextState(s, action); ok && !yield(action.String(), next) {
				return
			}
		}
	}
}

type rmResult struct {
	result     modelcheck.Result[rmState]
	properties []rmProperty
}

func (r *rmResult) Discovery(name string) ([]modelcheck.Step[rmState], bool) {
	for _, p := range r.properties {
		if p.Name == name {
			if p.Expectation == rmAlways {
				v, ok := r.result.Violation(name)
				return v.Trace, ok
			}
			return r.result.Witness(name)
		}
	}
	return nil, false
}
func (r *rmResult) AssertNoDiscovery(t *testing.T, name string) {
	t.Helper()
	if trace, ok := r.Discovery(name); ok {
		t.Errorf("unexpected discovery %s: %v", name, trace)
	}
}
func rmRun(t *testing.T, model rmLogin) *rmResult {
	t.Helper()
	props := rmProperties(model)
	sys := modelcheck.New(model.InitStates()...).Actor(rmActor{model}).Acyclic("acyclic")
	for _, p := range props {
		if p.Expectation == rmAlways {
			sys.Invariant(p.Name, func(s rmState) error {
				if !p.Condition(s) {
					return fmt.Errorf("invariant failed")
				}
				return nil
			})
		} else {
			sys.Reachable(p.Name, p.Condition)
		}
	}
	res := sys.Explore(modelcheck.Options{MaxStates: 5000000})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	return &rmResult{res, props}
}

// rmRequiredWitnesses are the reachability witnesses a scenario must reach,
// besides the faults.
func rmRequiredWitnesses(name string, kind HarnessKind) []string {
	switch name {
	case "refresh":
		return []string{"exchange_renews", "reuse_skips_exchange", "grant_lost_then_sign_in", "copy_installed"}
	case "handoff":
		return []string{"exchange_renews"}
	case "schedule", "refusal":
		return []string{"refused_token_is_skipped"}
	case "usage":
		return []string{"usage_query_renews", "refused_token_is_skipped"}
	case "adoption":
		return []string{"copy_adopted"}
	case "outsider":
		// The person's CLI renews by the harness's own rule, which for Codex
		// is due a day before the daemon's.
		if env := rmNewEnv(kind, rmMutantNone); env.nativePointMs() > 0 {
			return []string{"native_exchange_in_flight_when_daemon_spends"}
		}
	case "copies":
		if kind.CopiesOmitRefreshToken() {
			return []string{"exchange_renews"}
		}
		return []string{"exchange_renews", "copy_adopted"}
	}
	return nil
}

// rmCheckScenario: every property holds on one scenario, except the listed
// known defects, and the scenario fires every fault and reaches its
// witnesses.
func rmCheckScenario(t *testing.T, name string, model rmLogin, known []string) {
	t.Helper()
	kind := model.env.kind

	properties := rmProperties(model)
	faults := model.faultWitnesses()
	checker := rmRun(t, model)
	if checker.result.Truncated {
		t.Fatal("exploration truncated")
	}
	if v, ok := checker.result.Violation("acyclic"); ok {
		t.Error(modelcheck.FormatViolation(v))
	}
	for _, property := range properties {
		if property.Expectation == rmAlways && !cuContains(known, property.Name) {
			checker.AssertNoDiscovery(t, property.Name)
		}
	}
	for _, witness := range append(faults, rmRequiredWitnesses(name, kind)...) {
		if _, found := checker.Discovery(witness); !found {
			t.Errorf("scenario %s on %v never reaches %s", name, kind, witness)
		}
	}
	t.Logf("%s on %v: %d states, %d unique", name, kind, checker.result.Edges, checker.result.States)
}

func rmFinds(t *testing.T, name string, model rmLogin, property string) {
	t.Helper()
	checker := rmRun(t, model)
	if checker.result.Truncated {
		t.Fatal("exploration truncated")
	}
	path, ok := checker.Discovery(property)
	if !ok {
		t.Fatalf("%s: no discovery for %s", name, property)
	}
	moves := make([]string, 0, len(path)-1)
	for _, step := range path[1:] {
		moves = append(moves, step.Move)
	}
	t.Logf("%s -> %s in %d steps: %v", name, property, len(moves), moves)
}

// No scenario or test can turn a fault off: the model refuses to start.
func TestLoginRefreshMachineWithAFaultOffIsRefused(t *testing.T) {
	t.Parallel()
	model := rmRefreshScenario(HarnessKindClaude, rmMutantNone)
	model.budget.lost = 0
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("a model with a fault off was not refused")
		}
		if text := fmt.Sprint(recovered); !strings.Contains(text, "may not disable a fault") {
			t.Fatalf("unexpected panic: %v", recovered)
		}
	}()
	_ = model.InitStates()
}

var rmKinds = [4]HarnessKind{HarnessKindClaude, HarnessKindCodex, HarnessKindKimi, HarnessKindMuse}

// rmStrippedKinds are the harnesses whose session copies hold no refresh
// token (HarnessKind.CopiesOmitRefreshToken).
var rmStrippedKinds = [2]HarnessKind{HarnessKindClaude, HarnessKindCodex}

func TestLoginRefreshMachineRefreshScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "refresh", rmRefreshScenario(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineOutsiderScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "outsider", rmOutsider(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineScheduleScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "schedule", rmSchedule(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineRefusalScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		var known []string
		if kind != HarnessKindCodex {
			known = append(known,
				"canonical_never_regresses",
				"canonical_stays_on_the_signed_in_account",
				"live_grant_reaches_canonical")
		}
		rmCheckScenario(t, "refusal", rmRefusal(kind, rmMutantNone), known)
	}
}

func TestLoginRefreshMachineAccessOnlyScenario(t *testing.T) {
	t.Parallel()
	rmCheckScenario(t, "access_only", rmAccessOnly(HarnessKindClaude, rmMutantNone), []string{
		"canonical_never_regresses",
		"canonical_stays_on_the_signed_in_account",
		"live_grant_reaches_canonical",
	})
}

// What RefreshDecisionOf answers for the login reread under the lock, when it
// cannot be refreshed: use it if its access token is good, else there is
// nothing to renew.
func TestLoginRefreshMachineReusesAReplacementThatCannotRefresh(t *testing.T) {
	t.Parallel()
	rule := RefreshRuleAtExpiry
	facts := func(refreshable bool, expiresAtMs int64, refusal RefreshRefusal) GrantFacts {
		return GrantFacts{
			Refreshable:   refreshable,
			ExpiresAtMs:   &expiresAtMs,
			Refusal:       refusal,
			AccessPresent: true,
		}
	}
	wait := RefreshDecisionWait{}
	// The login the caller read has expired.
	first := facts(true, 10, RefreshRefusalNone)
	decide := func(reread GrantFacts) RefreshDecision {
		return RefreshDecisionOf(rule, &first, 100, RefreshAdmissionOpen, &reread)
	}
	expect := func(got, want RefreshDecision) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decision %#v, want %#v", got, want)
		}
	}
	// A valid access-only login: used.
	expect(decide(facts(false, 1_000, RefreshRefusalNone)), RefreshDecisionReuse{})
	// Expired, or one a session was refused on: nothing to use or renew.
	noAccess := facts(false, 1_000, RefreshRefusalNone)
	noAccess.AccessPresent = false
	for _, reread := range []GrantFacts{
		facts(false, 50, RefreshRefusalNone),
		facts(false, 1_000, RefreshRefusalRefused),
		noAccess,
	} {
		expect(decide(reread), wait)
	}
	// The first, unlocked read goes through the same decision. A caller that
	// needs a token now (the usage rule) takes a usable login as it finds it,
	// refreshable or not, with an expiry or without one.
	read := func(facts GrantFacts) RefreshDecision {
		return RefreshDecisionOf(rule, &facts, 100, RefreshAdmissionOpen, nil)
	}
	expect(read(facts(false, 1_000, RefreshRefusalNone)), RefreshDecisionReuse{})
	noExpiry := facts(true, 0, RefreshRefusalNone)
	noExpiry.ExpiresAtMs = nil
	expect(read(noExpiry), RefreshDecisionReuse{})
	// Expired, refused or absent: nothing it can serve with.
	for _, unusable := range []GrantFacts{
		facts(false, 50, RefreshRefusalNone),
		facts(false, 1_000, RefreshRefusalRefused),
		noAccess,
	} {
		expect(read(unusable), wait)
	}
	// A caller that renews ahead of expiry does not take a login that is not
	// due.
	scheduled := rule
	scheduled.UseNow = false
	notDue := facts(false, 1_000, RefreshRefusalNone)
	expect(RefreshDecisionOf(scheduled, &notDue, 100, RefreshAdmissionOpen, nil), wait)
	// The caller had no reason to renew: nothing to reuse either.
	current := facts(true, 1_000, RefreshRefusalNone)
	accessOnly := facts(false, 1_000, RefreshRefusalNone)
	expect(RefreshDecisionOf(rule, &current, 100, RefreshAdmissionOpen, &accessOnly), wait)
}

func TestLoginRefreshMachineSignoutScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "signout", rmSignout(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineUsageScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "usage", rmUsage(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineHandoffScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "handoff", rmHandoff(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineDisabledScenario(t *testing.T) {
	t.Parallel()
	// Only Claude's and Codex's copies cannot refresh: the others renew
	// through the copy.
	for _, kind := range rmStrippedKinds {
		rmCheckScenario(t, "disabled", rmDisabled(kind, rmMutantNone), nil)
	}
}

func TestLoginRefreshMachineAdoptionScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmKinds {
		rmCheckScenario(t, "adoption", rmAdoption(kind, rmMutantNone), nil)
	}
}

// Claude's and Codex's copies carry no refresh token (#1490, #1874), so only
// the daemon spends it. The other harnesses' copies do (#1824, known defect
// below).
func TestLoginRefreshMachineCopiesScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmStrippedKinds {
		rmCheckScenario(t, "copies", rmCopies(kind, rmMutantNone), nil)
	}
	for _, kind := range []HarnessKind{HarnessKindKimi, HarnessKindMuse} {
		rmCheckScenario(t, "copies", rmCopies(kind, rmMutantNone), []string{"refresh_token_spent_once"})
	}
}

// An account switch: where a copy of the old account can refresh, it can come
// back over the new login.
func TestLoginRefreshMachineSwitchScenario(t *testing.T) {
	t.Parallel()
	for _, kind := range rmStrippedKinds {
		rmCheckScenario(t, "switch", rmSwitch(kind, rmMutantNone), nil)
	}
	for _, kind := range []HarnessKind{HarnessKindKimi, HarnessKindMuse} {
		rmCheckScenario(t, "switch", rmSwitch(kind, rmMutantNone), rmKnownDefectProperties)
	}
}

// -- mutants: one removed rule each, a past defect reintroduced ---------------

// rmMutantCase is a mutant, the property it breaks, and the scenario that
// shows it.
type rmMutantCase struct {
	mutant   rmMutant
	property string
	scenario func(rmMutant) rmLogin
}

// rmMutants is one mutant per catalogued defect that a pure decision can
// express: the property it breaks, the scenario that shows it. Each scenario
// holds that property without the mutant.
func rmMutants() []rmMutantCase {
	kind := func(k HarnessKind, f func(HarnessKind, rmMutant) rmLogin) func(rmMutant) rmLogin {
		return func(m rmMutant) rmLogin { return f(k, m) }
	}
	local := func(k HarnessKind, f func(HarnessKind, rmMutant) rmLogin) func(rmMutant) rmLogin {
		return func(m rmMutant) rmLogin { return f(k, m).withCommitLock(rmCommitLockLocal) }
	}
	return []rmMutantCase{
		{rmMutantCopiesKeepRefreshToken, "refresh_token_spent_once", kind(HarnessKindClaude, rmCopies)},
		{rmMutantCopiesKeepRefreshToken, "refresh_token_spent_once", kind(HarnessKindCodex, rmCopies)},
		{rmMutantNoRereadUnderLock, "refresh_token_spent_once", kind(HarnessKindClaude, rmRefreshScenario)},
		{rmMutantNoRereadUnderLock, "refresh_token_spent_once", kind(HarnessKindKimi, rmRefreshScenario)},
		{rmMutantLockKeyedByAlias, "refresh_token_spent_once", kind(HarnessKindClaude, rmRefreshScenario)},
		{rmMutantLockKeyedByAlias, "refresh_token_spent_once", kind(HarnessKindMuse, rmRefreshScenario)},
		{rmMutantInstallWithoutReread, "older_copy_never_replaces_newer", local(HarnessKindCodex, rmLegacySwitch)},
		{rmMutantAdoptsOlderCopy, "canonical_never_regresses", local(HarnessKindCodex, rmLegacySwitch)},
		{rmMutantCanonicalAdoptsStrippedCopy, "stripped_copy_never_replaces_canonical", kind(HarnessKindClaude, rmAdoption)},
		{rmMutantCanonicalAdoptsStrippedCopy, "stripped_copy_never_replaces_canonical", kind(HarnessKindCodex, rmAdoption)},
		{rmMutantCanonicalNeverAdoptsCopies, "live_grant_reaches_canonical", kind(HarnessKindClaude, rmAdoption)},
		{rmMutantCanonicalNeverAdoptsCopies, "live_grant_reaches_canonical", kind(HarnessKindCodex, rmAdoption)},
		{rmMutantCanonicalNeverAdoptsCopies, "live_grant_reaches_canonical", kind(HarnessKindKimi, rmAdoption)},
		{rmMutantRenewalIgnoresAdmission, "handoff_does_not_cancel_an_exchange", kind(HarnessKindClaude, rmHandoff)},
		{rmMutantExchangeDeadline, "spent_grant_is_never_abandoned", kind(HarnessKindClaude, rmRefreshScenario)},
		{rmMutantNoRenewerForLiveCopies, "live_stripped_copy_has_a_renewer", kind(HarnessKindClaude, rmDisabled)},
		{rmMutantNoRenewerForLiveCopies, "live_stripped_copy_has_a_renewer", kind(HarnessKindCodex, rmDisabled)},
		{rmMutantNoRenewerForLiveCopies, "login_is_renewed_or_reported", kind(HarnessKindClaude, rmDisabled)},
		{rmMutantNoRenewerForLiveCopies, "login_is_renewed_or_reported", kind(HarnessKindCodex, rmDisabled)},
		{rmMutantRenewalDropsSchedule, "login_is_renewed_or_reported", kind(HarnessKindClaude, rmSchedule)},
		{rmMutantDueRuleNeverFires, "login_is_renewed_or_reported", kind(HarnessKindClaude, rmRefreshScenario)},
		{rmMutantStaleClock, "reuse_never_hands_back_a_due_login", kind(HarnessKindClaude, rmRefreshScenario)},
		{rmMutantRetriesRefusedToken, "refused_refresh_token_is_not_retried", kind(HarnessKindClaude, rmSchedule)},
		{rmMutantUsagePathBypassesOwner, "refused_refresh_token_is_not_retried", kind(HarnessKindClaude, rmUsage)},
		{rmMutantRejectsAccessOnlyReplacement, "usage_uses_a_valid_replacement", kind(HarnessKindClaude, rmAccessOnly)},
		{rmMutantVanishedLoginKeepsRecord, "refusal_record_follows_the_stored_login", kind(HarnessKindClaude, rmSignout)},
		{rmMutantUnreadableLoginClearsRecord, "refusal_record_follows_the_stored_login", kind(HarnessKindClaude, rmSignout)},
		{rmMutantFirstReadRejectsReplacement, "usage_uses_a_valid_replacement", kind(HarnessKindClaude, rmAccessOnly)},
		{rmMutantCancellationDropsRecord, "refused_refresh_token_is_not_retried", kind(HarnessKindClaude, rmUsage)},
		{rmMutantServerErrorStopsRenewal, "sign_in_only_after_the_provider_refused", kind(HarnessKindClaude, rmUsage)},
		{rmMutantNoticeSurvivesLogin, "sign_in_notice_matches_the_login", kind(HarnessKindClaude, rmRefusal)},
		{rmMutantDeferralReportedAsSignIn, "sign_in_only_after_the_provider_refused", kind(HarnessKindClaude, rmHandoff)},
		{rmMutantCommitLockAcrossIo, "commit_lock_is_never_held_across_io", local(HarnessKindCodex, rmOutsider)},
		{rmMutantCommitLockBeforeQueue, "commit_lock_is_never_held_across_io", local(HarnessKindCodex, rmLegacySwitch)},
		{rmMutantFlushInsideCommitLock, "commit_lock_is_never_held_across_io", local(HarnessKindCodex, rmLegacySwitch)},
	}
}

func TestLoginRefreshMachineMutants(t *testing.T) {
	t.Parallel()
	// The cache is runtime-only; compare the complete scenario inputs instead.
	type baseline struct {
		model   rmLogin
		checker *rmResult
	}
	var baselines []baseline
	for _, row := range rmMutants() {
		model := row.scenario(rmMutantNone)
		model.cache = nil
		var checker *rmResult
		for _, b := range baselines {
			if reflect.DeepEqual(b.model, model) {
				checker = b.checker
				break
			}
		}
		if checker == nil {
			checker = rmRun(t, row.scenario(rmMutantNone))
			baselines = append(baselines, baseline{model, checker})
		}
		checker.AssertNoDiscovery(t, row.property)
		rmFinds(t, fmt.Sprintf("%v on %v", row.mutant, row.scenario(row.mutant).env.kind), row.scenario(row.mutant), row.property)
	}
}

// -- known defects -------------------------------------------------------------

// Where a session's copy holds the refresh token (every harness but Claude and
// Codex), the copy's harness and the daemon both spend one single-use token.
// Known defect #1824; the daemon cannot strip the other harnesses' copies until
// it is verified that they run from a copy without one (#1874).
func TestLoginRefreshMachineKnownDefectCopiesSpendTheRefreshTokenTwice(t *testing.T) {
	t.Parallel()
	for _, kind := range rmStrippedKinds {
		rmRun(t, rmCopies(kind, rmMutantNone)).AssertNoDiscovery(t, "refresh_token_spent_once")
	}
	for _, kind := range []HarnessKind{HarnessKindKimi, HarnessKindMuse} {
		rmFinds(t, "copies", rmCopies(kind, rmMutantNone), "refresh_token_spent_once")
	}
}

// After the person signs in to another account, a refresh of the old
// account's copy is newer than the new login, and the pull makes it the
// profile's login again. Freshness orders the copies and knows no account.
// Known defect #1830.
func TestLoginRefreshMachineKnownDefectAnAccountSwitchIsUndoneByARefreshedCopy(t *testing.T) {
	t.Parallel()
	for _, kind := range rmStrippedKinds {
		rmRun(t, rmSwitch(kind, rmMutantNone)).
			AssertNoDiscovery(t, "canonical_stays_on_the_signed_in_account")
	}
	for _, kind := range []HarnessKind{HarnessKindKimi, HarnessKindMuse} {
		rmFinds(t, "switch", rmSwitch(kind, rmMutantNone), "canonical_stays_on_the_signed_in_account")
	}
}

// A pull decides under the profile's lock and writes a moment later. The
// person's own `login` writes outside every lock Mjolnir takes, so it can land
// between, and the pull writes the old copy over the new login. The window is
// microseconds. Known limit for every harness whose login takes no lock
// Mjolnir holds: Kimi, Muse and Claude, of which this test checks Kimi and
// Muse. Codex is closed: Mjolnir holds its commit lock, `auth.json.lock`,
// across each read, comparison and rename (#1839), so the model finds no lost
// update for it. The hold's rule is commit_lock_is_never_held_across_io: a hold
// that queues, flushes or waits on another process loses grants instead (its
// mutants).
func TestLoginRefreshMachineKnownDefectAnAdoptOverwritesALoginWrittenDuringIt(t *testing.T) {
	t.Parallel()
	for _, kind := range []HarnessKind{HarnessKindKimi, HarnessKindMuse} {
		rmFinds(t, "switch", rmSwitch(kind, rmMutantNone), "canonical_never_regresses")
	}
	rmRun(t, rmSwitch(HarnessKindCodex, rmMutantNone)).AssertNoDiscovery(t, "canonical_never_regresses")
}

// A renewal writes its new login without comparing it with what the file
// holds, so a login the person made while it ran is overwritten by the
// renewal of the account they left. Codex's own commit compares first, and
// drops the new tokens instead. Known defect #1831.
func TestLoginRefreshMachineKnownDefectALoginDuringARenewalIsOverwritten(t *testing.T) {
	t.Parallel()
	rmRun(t, rmRefreshingLogin(HarnessKindCodex, rmMutantNone)).AssertNoDiscovery(t, "canonical_never_regresses")
	for _, kind := range []HarnessKind{HarnessKindClaude, HarnessKindKimi, HarnessKindMuse} {
		rmFinds(t, "refreshing_login", rmRefreshingLogin(kind, rmMutantNone), "canonical_never_regresses")
	}
}

// A permanent refusal stops both scheduled and usage exchanges of the same
// refresh token until the stored login changes. A server error allows a retry.
func TestLoginRefreshMachineARefusedRefreshTokenIsNotRetried(t *testing.T) {
	t.Parallel()
	require := func(checker *rmResult, name string) {
		t.Helper()
		if _, found := checker.Discovery(name); !found {
			t.Fatalf("no discovery for %s", name)
		}
	}
	for _, kind := range rmKinds {
		checker := rmRun(t, rmSchedule(kind, rmMutantNone))
		checker.AssertNoDiscovery(t, "refused_refresh_token_is_not_retried")
		checker.AssertNoDiscovery(t, "sign_in_notice_matches_the_login")
		require(checker, "grant_lost_then_sign_in")
		require(checker, "refused_token_is_skipped")
		checker = rmRun(t, rmUsage(kind, rmMutantNone))
		checker.AssertNoDiscovery(t, "refused_refresh_token_is_not_retried")
		checker.AssertNoDiscovery(t, "sign_in_only_after_the_provider_refused")
		require(checker, "usage_query_renews")
		require(checker, "refused_token_is_skipped")
	}
}

// Where the provider does not rotate refresh tokens, copies cannot diverge,
// and the properties that depend on rotation are vacuous: no spend is
// refused, so no grant is lost.
func TestLoginRefreshMachineWithoutRotationNoGrantIsLost(t *testing.T) {
	t.Parallel()
	model := rmCopies(HarnessKindCodex, rmMutantNone)
	model.env.rotates = false
	checker := rmRun(t, model)
	checker.AssertNoDiscovery(t, "refresh_token_spent_once")
	checker.AssertNoDiscovery(t, "grant_lost_then_sign_in")
}

// The worst case for a Claude renewal: the daemon, and the `claude auth login`
// child it runs, die after the provider spent the refresh token and before the
// new login reached the file. Nothing can reverse the spend; the profile holds
// a spent token, the next renewal is refused, and the person is told to sign
// in again.
func TestLoginRefreshMachineACrashBetweenSpendAndPersistEndsInSignInNeeded(t *testing.T) {
	t.Parallel()
	model := rmSchedule(HarnessKindClaude, rmMutantNone)
	state := model.InitStates()[0]
	step := func(action rmAction) {
		t.Helper()
		next, ok := model.NextState(state, action)
		if !ok {
			t.Fatalf("action %v is not enabled", action)
		}
		state = next
	}
	step(rmAction{kind: rmActTick})
	step(rmAction{kind: rmActWake, n: 0})
	step(rmAction{kind: rmActAcquire, n: 0})
	step(rmAction{kind: rmActDecide, n: 0})
	// The exchange has spent the token: the reply is in flight, the file is
	// unchanged.
	if state.world.canon != modelSome(rmOld) {
		t.Fatalf("canon %v", state.world.canon)
	}
	step(rmAction{kind: rmActDaemonCrash, n: 0})
	if state.world.canon != modelSome(rmOld) {
		t.Fatal("the new login was never stored")
	}
	if state.world.lost&rmBit(rmOld.stamp) == 0 {
		t.Fatal("the spent grant is not lost")
	}
	if state.world.visible {
		t.Fatal("the notice is visible already")
	}
	// The restarted daemon finds the login still due, spends the spent token,
	// and the provider refuses it.
	step(rmAction{kind: rmActBreakStale, n: 0})
	step(rmAction{kind: rmActWake, n: 0})
	step(rmAction{kind: rmActAcquire, n: 0})
	step(rmAction{kind: rmActDecide, n: 0})
	step(rmAction{kind: rmActDeliver, req: rmRequest{kind: rmReqExchange, r: 0}})
	if !state.world.visible {
		t.Fatal("the person is told to sign in again")
	}
	if !state.world.revoked[0] {
		t.Fatal("the family is not revoked")
	}
	if state.world.reuseUnexplained {
		t.Fatal("the reuse is unexplained")
	}
}

// Mutating Mjolnir's holds of the commit lock: a hold across the worker's
// replies makes a native commit wait out its bound and drop the grant it just
// obtained.
func TestLoginRefreshMachineCommitLockHeldAcrossIoLosesAGrant(t *testing.T) {
	t.Parallel()
	base := rmOutsider(HarnessKindCodex, rmMutantNone).withCommitLock(rmCommitLockLocal)
	rmRun(t, base).AssertNoDiscovery(t, "commit_times_out")
	rmFinds(t, "across io",
		rmOutsider(HarnessKindCodex, rmMutantCommitLockAcrossIo).withCommitLock(rmCommitLockLocal),
		"commit_times_out")
}

// Codex renews a login whose `last_refresh` is older than eight days, a day
// before the daemon does, so the person's CLI can begin an exchange the daemon
// does not yet want, and the daemon can begin its own while that one is in
// flight. With the daemon's rule for the harness the clock has no such point,
// and the ordering is never explored. A session's copy holds no refresh token
// (#1874), so only the person's CLI is such a refresher.
func TestLoginRefreshMachineCodexRenewsBeforeTheDaemon(t *testing.T) {
	t.Parallel()
	model := rmOutsider(HarnessKindCodex, rmMutantNone)
	rmFinds(t, "codex", model, "native_exchange_in_flight_when_daemon_spends")
	model.env.nativeRule = model.env.rule
	rmRun(t, model).AssertNoDiscovery(t, "native_exchange_in_flight_when_daemon_spends")
	rmRun(t, rmCopies(HarnessKindCodex, rmMutantNone)).AssertNoDiscovery(t, "native_exchange_in_flight_when_daemon_spends")
}

// -- coverage of the catalogue -----------------------------------------------

// rmNoMutant: the properties each mutant, a known defect or a reason covers.
var rmNoMutant = [][2]string{{
	"canonical_stays_on_the_signed_in_account",
	"known defect: freshness orders copies and knows no account, so there is no production " +
		"decision to remove; the fix adds one",
}}

func TestLoginRefreshMachineEveryPropertyHasAMutantOrAReason(t *testing.T) {
	t.Parallel()
	var covered []string
	for _, row := range rmMutants() {
		covered = append(covered, row.property)
	}
	listed := func(table [][2]string, name string) bool {
		for _, entry := range table {
			if entry[0] == name {
				return true
			}
		}
		return false
	}
	for _, property := range rmProperties(rmRefreshScenario(HarnessKindClaude, rmMutantNone)) {
		if property.Expectation == rmSometimes {
			continue
		}
		name := property.Name
		if !cuContains(covered, name) && !listed(rmNoMutant, name) {
			t.Errorf("property %s has no mutant or listed reason", name)
		}
	}
}

// rmRow is what covers one row of the defect catalogue (G1 and G2).
type rmRow struct {
	mutant rmMutant
	hasM   bool
	// why: the catalogue marks it as needing a real lock, Keychain, subprocess
	// or file (an integration test pins it, not the model), or the decision
	// belongs to another model, or has nothing to mutate.
	why string
}

// rmRows is every G1 and G2 row of
// `.agents/docs/login-model/login-defect-catalogue.md`.
func rmRows() [][2]any {
	mutant := func(m rmMutant) rmRow { return rmRow{mutant: m, hasM: true} }
	reason := func(why string) rmRow { return rmRow{why: why} }
	return [][2]any{
		{"G1-1", mutant(rmMutantCopiesKeepRefreshToken)},
		{"G1-2", reason("Kimi's vendor lock directory: locking.rs tests")},
		{"G1-3", reason("Codex rewrites a link's target: tests/e2e/codex_linked_login.py")},
		{"G1-4", mutant(rmMutantDueRuleNeverFires)},
		{"G1-5", mutant(rmMutantNoRereadUnderLock)},
		{"G1-6", mutant(rmMutantCopiesKeepRefreshToken)},
		{"G1-7", reason("macOS Keychain")},
		{"G1-8", mutant(rmMutantNoRenewerForLiveCopies)},
		{"G1-9", mutant(rmMutantRenewalDropsSchedule)},
		{"G1-10", mutant(rmMutantNoRereadUnderLock)},
		{"G1-11", mutant(rmMutantRenewalIgnoresAdmission)},
		{"G1-12", mutant(rmMutantExchangeDeadline)},
		{"G1-13", reason("a Windows host without claude.cmd")},
		{"G1-14", reason("the prompt delivery after another daemon's renewal is a timing property of " +
			"the 60 s tick and the wake, and the delivery model (L2) owns the trigger")},
		{"G1-15", reason("Muse's lock and refresh endpoint")},
		{"G1-16", reason("Codex app-server's cached failure")},
		{"G2-1", mutant(rmMutantInstallWithoutReread)},
		{"G2-2", reason("RejectedLogins: the delivery model (L2) owns the refusal record")},
		{"G2-3", mutant(rmMutantCanonicalNeverAdoptsCopies)},
		{"G2-4", mutant(rmMutantCanonicalAdoptsStrippedCopy)},
		{"G2-5", reason("OpenCode's database")},
		{"G2-6", reason("retired: mcode no longer copies an OAuth login")},
		{"G2-7", reason("the RQL engine's copy staging has no decision in the sync or refresh slots")},
		{"G2-8", reason("a linked login's ownership on a staged home: custody (L3)")},
	}
}

func TestLoginRefreshMachineEveryPureRowHasAMutant(t *testing.T) {
	t.Parallel()
	var tested []rmMutant
	for _, row := range rmMutants() {
		tested = append(tested, row.mutant)
	}
	hasMutant := func(want rmMutant) bool {
		for _, m := range tested {
			if m == want {
				return true
			}
		}
		return false
	}
	rows := rmRows()
	for _, group := range []struct {
		name  string
		count int
	}{{"G1", 16}, {"G2", 8}} {
		for number := 1; number <= group.count; number++ {
			id := fmt.Sprintf("%s-%d", group.name, number)
			listed := false
			for _, row := range rows {
				if row[0].(string) == id {
					listed = true
				}
			}
			if !listed {
				t.Errorf("catalogue row %s is not listed", id)
			}
		}
	}
	for _, entry := range rows {
		id, row := entry[0].(string), entry[1].(rmRow)
		if row.hasM {
			if !hasMutant(row.mutant) {
				t.Errorf("row %s names %v, which no mutant test runs", id, row.mutant)
			}
		} else if row.why == "" {
			t.Errorf("row %s has no stated reason", id)
		}
	}
	// The mutants that guard the lock and install rules beyond the rows.
	for _, mutant := range []rmMutant{
		rmMutantLockKeyedByAlias,
		rmMutantAdoptsOlderCopy,
		rmMutantDeferralReportedAsSignIn,
		rmMutantStaleClock,
		rmMutantRetriesRefusedToken,
		rmMutantUsagePathBypassesOwner,
		rmMutantServerErrorStopsRenewal,
		rmMutantCancellationDropsRecord,
		rmMutantVanishedLoginKeepsRecord,
		rmMutantUnreadableLoginClearsRecord,
		rmMutantRejectsAccessOnlyReplacement,
		rmMutantFirstReadRejectsReplacement,
		rmMutantNoticeSurvivesLogin,
		rmMutantCommitLockAcrossIo,
		rmMutantCommitLockBeforeQueue,
		rmMutantFlushInsideCommitLock,
	} {
		if !hasMutant(mutant) {
			t.Errorf("%v has no mutant test", mutant)
		}
	}
}
