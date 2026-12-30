// Port of mj-core/src/credentials/refresh_machine.rs.
//
// Decisions for who may refresh a shared login, when, and which copy of it
// may replace a stored one. Callers perform the effects: they read the login,
// take the destination lock, spend the refresh token and write the file. Each
// function reads the facts it is given and nothing else: no I/O, no clock.
//
//   - RefreshDecisionOf and RefreshRule: is this login due, and given a
//     handoff and a reread under the lock, should this process wait, defer,
//     take the lock, reuse another process's renewal, or spend the token?
//   - InstallOutcomeOf: does an incoming copy replace the stored one?
//   - LockSlot: which locks guard a credential slot, and who else takes them.
//   - RenewalWake and NeedsGrantTask: when the daemon looks again, and which
//     profiles it must keep renewed.
//
// The model in refresh_machine/model.rs runs the same functions under every
// ordering of daemon and worker crashes, lost replies, concurrent refreshers,
// provider token rotation and the person's own CLI. See
// `.agents/plans/model-checked-login-sync.md`.

package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"time"
)

// ---------------------------------------------------------------------------
// Which copy replaces the stored login
// ---------------------------------------------------------------------------

// InstallPolicy is who owns the destination file, which decides what may
// replace it.
type InstallPolicy int

const (
	// InstallPolicyCanonical is the profile's own login: only a strictly
	// newer copy replaces it, and a copy without a refresh token never
	// replaces one that has it, because that would drop the grant the daemon
	// alone refreshes. A stripped session copy cannot restore a logged-out profile.
	InstallPolicyCanonical InstallPolicy = iota
	// InstallPolicySessionCopy is a harness's copy of the login. Also
	// replaced by a same-expiry copy without a refresh token, which is how a
	// copy staged before the daemon became the only refresher converges
	// (#1490).
	InstallPolicySessionCopy
)

// InstallOutcome is whether an incoming copy replaces the stored one.
type InstallOutcome int

const (
	InstallOutcomeReplace InstallOutcome = iota
	InstallOutcomeKeep
)

// InstallOutcomeOf is `install_outcome`: whether incoming replaces current
// under policy. Every installer asks this with the destination read again
// under its lock.
func InstallOutcomeOf(
	policy InstallPolicy,
	kind HarnessKind,
	current *CredentialSnapshot, currentBytes []byte,
	incoming *CredentialSnapshot, incomingBytes []byte,
) InstallOutcome {
	if replaces(policy, kind, current, currentBytes, incoming, incomingBytes) {
		return InstallOutcomeReplace
	}
	return InstallOutcomeKeep
}

func replaces(
	policy InstallPolicy,
	kind HarnessKind,
	current *CredentialSnapshot, currentBytes []byte,
	incoming *CredentialSnapshot, incomingBytes []byte,
) bool {
	if Reconcile(current, incoming) == SyncActionPull {
		incomingHoldsGrant := CredentialHoldsRefreshToken(kind, incomingBytes)
		return policy == InstallPolicySessionCopy ||
			incomingHoldsGrant ||
			(CredentialAdoptableAsCanonical(kind, incomingBytes) && !CredentialHoldsRefreshToken(kind, currentBytes))
	}
	return policy == InstallPolicySessionCopy &&
		kind.CopiesOmitRefreshToken() &&
		!CredentialHoldsRefreshToken(kind, incomingBytes) &&
		current.Present &&
		current.Fingerprint != incoming.Fingerprint &&
		((current.FreshnessEpochMs != nil && incoming.FreshnessEpochMs != nil && *current.FreshnessEpochMs == *incoming.FreshnessEpochMs) ||
			(current.FreshnessEpochMs == nil && incoming.FreshnessEpochMs == nil && bytes.Equal(CredentialCopyForHarness(kind, currentBytes), incomingBytes)))
}

// ---------------------------------------------------------------------------
// When a login is due, and who spends its refresh token
// ---------------------------------------------------------------------------

// RefreshRule is how far ahead of its expiry a harness's login is refreshed.
// One rule per harness; HarnessKind.RefreshRule names it.
type RefreshRule struct {
	// MinimumLeadMs is the refresh lead when the login's life is unknown or
	// short.
	MinimumLeadMs int64
	// LifetimeDivisor, when set, makes the lead at least the login's life
	// divided by it.
	LifetimeDivisor *int64
	// UnitMs is the resolution of the harness's own arithmetic: Kimi and Muse
	// count seconds, so the lead is rounded down to whole seconds.
	UnitMs int64
	// Inclusive: whether a login with exactly the lead left is due (Claude),
	// or only one with less (Codex, Kimi, Muse).
	Inclusive bool
	// UseNow: the caller needs a token it can use now (a usage request), not
	// a renewal ahead of expiry: a login read that is not due is then used
	// when its access token is usable, refreshable or not.
	UseNow bool
}

// ClaudeGrantRefreshLead: Claude access tokens last 8 hours (observed:
// `expiresAt` is the issue time plus 8 h). The daemon refreshes when less than
// half of that remains, which leaves every session copy, none of which can
// refresh, 4 hours of valid token while no daemon runs (#1490).
const ClaudeGrantRefreshLead = 4 * time.Hour

// codexMinimumRefreshMargin is the shortest gap to expiry the daemon leaves
// a Codex login sitting at. A token with a long life gets a proportionally
// wider margin, because the poll interval buys nothing once the whole life is
// short.
//
// The daemon is the only refresher of a Codex login: session copies hold an
// empty refresh token (CopiesOmitRefreshToken), and Codex rereads auth.json
// inside its own five-minute window before expiry
// (`CHATGPT_ACCESS_TOKEN_REFRESH_WINDOW_MINUTES = 5`, codex-rs 0.170.0
// manager.rs) instead of spending anything. A renewal must therefore reach
// every copy before that window opens. The lead is never below 60 minutes;
// the renewal itself waits for at most one quota poll or grant refresher
// recheck (accounts.QuotaRefreshInterval, 10 minutes; the poll renews an
// enabled Codex login, the refresher one that is disabled or held by a usage
// limit) and the delivery for at most one credential sync tick (SyncInterval,
// 60 seconds). That leaves at least 60 - 10 - 1 = 49 minutes of valid token in
// every copy when it is replaced, ten times the five-minute window.
const codexMinimumRefreshMargin = 60 * time.Minute

// kimiMinimumRefreshMargin: Kimi refreshes when half its life or five
// minutes remain, whichever is more.
const kimiMinimumRefreshMargin = 300 * time.Second

// museRefreshAhead: Muse refreshes this long before the recorded expiry. It
// spans two quota polls, so the credential sync hands the new login to
// running sessions before their copies run out and have to spend the same
// refresh token themselves.
const museRefreshAhead = 20 * time.Minute

// RefreshRuleAtExpiry: a login is due once it has expired. The rule of a
// usage request, which needs a valid token now and renews no earlier.
var RefreshRuleAtExpiry = RefreshRule{
	MinimumLeadMs:   0,
	LifetimeDivisor: nil,
	UnitMs:          1,
	Inclusive:       true,
	UseNow:          true,
}

// LeadMs is the milliseconds ahead of expiry at which a login whose access
// token lives lifetimeMs is due. lifetimeMs is nil when unknown.
func (r RefreshRule) LeadMs(lifetimeMs *int64) int64 {
	fraction := int64(0)
	if r.LifetimeDivisor != nil {
		unit := max(r.UnitMs, 1)
		var lifetime int64
		if lifetimeMs != nil {
			lifetime = *lifetimeMs
		}
		fraction = lifetime / unit / max(*r.LifetimeDivisor, 1) * unit
	}
	return max(r.MinimumLeadMs, fraction)
}

// RefreshRule is the rule of the harnesses the daemon refreshes ahead of
// expiry. Grok, Antigravity and OpenCode refresh their own logins on demand;
// the second result is false for them (Rust's None).
func (k HarnessKind) RefreshRule() (RefreshRule, bool) {
	ms := func(duration time.Duration) int64 { return duration.Milliseconds() }
	divisor := func(value int64) *int64 { return &value }
	switch k {
	case HarnessKindClaude:
		return RefreshRule{
			MinimumLeadMs: ms(ClaudeGrantRefreshLead),
			UnitMs:        1,
			Inclusive:     true,
			UseNow:        false,
		}, true
	case HarnessKindCodex:
		return RefreshRule{
			MinimumLeadMs:   ms(codexMinimumRefreshMargin),
			LifetimeDivisor: divisor(10),
			UnitMs:          1,
			Inclusive:       false,
			UseNow:          false,
		}, true
	case HarnessKindKimi:
		return RefreshRule{
			MinimumLeadMs:   ms(kimiMinimumRefreshMargin),
			LifetimeDivisor: divisor(2),
			UnitMs:          1000,
			Inclusive:       false,
			UseNow:          false,
		}, true
	case HarnessKindMuse, HarnessKindMuseNative:
		return RefreshRule{
			MinimumLeadMs: ms(museRefreshAhead),
			UnitMs:        1000,
			Inclusive:     false,
			UseNow:        false,
		}, true
	case HarnessKindGrok, HarnessKindAntigravity, HarnessKindOpenCode, HarnessKindDsh, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe:
		return RefreshRule{}, false
	}
	panic("unclassified harness kind")
}

// RefreshRefusal is what the provider (or the harness's own check) said about
// the access token of the login that was read.
type RefreshRefusal int

const (
	// RefreshRefusalNone: nothing says the token was refused.
	RefreshRefusalNone RefreshRefusal = iota
	// RefreshRefusalRefused: this token was refused: refresh it whatever its
	// expiry.
	RefreshRefusalRefused
	// RefreshRefusalSuperseded: a refusal named a token that has since been
	// replaced. Another process already renewed it, whatever the new token's
	// expiry.
	RefreshRefusalSuperseded
)

// GrantFacts is what a refresher knows about the login it read.
type GrantFacts struct {
	// Refreshable: whether this process could spend the login's refresh
	// token.
	Refreshable bool
	// ExpiresAtMs is when the access token stops working, in epoch
	// milliseconds.
	ExpiresAtMs *int64
	// LifetimeMs is how long the access token lived when it was issued, when
	// known.
	LifetimeMs *int64
	Refusal    RefreshRefusal
	// AccessPresent: whether the login holds an access token at all.
	AccessPresent bool
	// RefreshFingerprint is a fingerprint of what the exchange sends for this
	// login: its refresh token, and for Claude also the client ID and scopes.
	RefreshFingerprint *uint64
	// RefusedFingerprint is the exchange the provider refused (HTTP 400, 401
	// or 403, or Claude Code's warning that it was consumed), as the one
	// refresher of this login slot has recorded it. Sending it again can only
	// be refused again, until the stored login changes.
	RefusedFingerprint *uint64
}

// RefreshTokenFingerprint is a fingerprint of a refresh token that is safe to
// keep in memory and logs.
func RefreshTokenFingerprint(token string) uint64 {
	digest := sha256.Sum256([]byte(token))
	return binary.BigEndian.Uint64(digest[:8])
}

// accessUsable: the access token can still be used at nowMs: there is one, it
// has not expired, and it is not one that was refused. A login that cannot be
// refreshed can still be used while this holds.
func (f *GrantFacts) accessUsable(nowMs int64) bool {
	return f.AccessPresent &&
		f.Refusal != RefreshRefusalRefused &&
		(f.ExpiresAtMs == nil || *f.ExpiresAtMs > nowMs)
}

// refreshAlreadyRefused: this login's refresh token is the one the provider
// refused.
func (f *GrantFacts) refreshAlreadyRefused() bool {
	return f.RefreshFingerprint != nil && f.RefusedFingerprint != nil &&
		*f.RefreshFingerprint == *f.RefusedFingerprint
}

// RefreshDueAt is the epoch time at which the login becomes due, or false
// when this process cannot refresh it or it names no expiry.
func RefreshDueAt(rule RefreshRule, facts *GrantFacts) (int64, bool) {
	if !facts.Refreshable || facts.ExpiresAtMs == nil {
		return 0, false
	}
	dueAt := SaturatingSubInt64(*facts.ExpiresAtMs, rule.LeadMs(facts.LifetimeMs))
	if rule.Inclusive {
		return dueAt, true
	}
	return SaturatingAddInt64(dueAt, 1), true
}

// refreshDue: whether a refresh is due at nowMs: refused, or inside the lead.
func refreshDue(rule RefreshRule, facts *GrantFacts, nowMs int64) bool {
	if !facts.Refreshable {
		return false
	}
	if facts.Refusal == RefreshRefusalRefused {
		return true
	}
	dueAt, ok := RefreshDueAt(rule, facts)
	return ok && dueAt <= nowMs
}

// RefreshAdmission is whether the daemon's handoff is waiting for its work to
// drain.
type RefreshAdmission int

const (
	RefreshAdmissionOpen RefreshAdmission = iota
	RefreshAdmissionDraining
)

// DeferReason is why a due refresh waits.
type DeferReason int

const (
	// DeferReasonHandoffDraining: a handoff is waiting: a renewal that has
	// not begun does not delay it, and the next daemon decides again from the
	// file.
	DeferReasonHandoffDraining DeferReason = iota
)

// RefreshDecision is what a refresher does.
//
//sumtype:decl
type RefreshDecision interface {
	isRefreshDecision()
}

// RefreshDecisionWait: nothing to spend: no refresh token, or enough life
// left. The login becomes due at DueAtMs when it names one (nil otherwise).
type RefreshDecisionWait struct{ DueAtMs *int64 }

// RefreshDecisionDefer: due, but not now.
type RefreshDecisionDefer struct{ Reason DeferReason }

// RefreshDecisionLock: due: take the destination lock, read the login again,
// and decide again.
type RefreshDecisionLock struct{}

// RefreshDecisionReuse: another process renewed it while this one waited for
// the lock.
type RefreshDecisionReuse struct{}

// RefreshDecisionExchange: spend the refresh token.
type RefreshDecisionExchange struct{}

// RefreshDecisionRefused: due, but the provider already refused this login's
// refresh token: spending it again cannot succeed. Nothing is exchanged until
// the stored login changes (or the daemon restarts, which forgets the
// refusal).
type RefreshDecisionRefused struct{}

func (RefreshDecisionWait) isRefreshDecision()     {}
func (RefreshDecisionDefer) isRefreshDecision()    {}
func (RefreshDecisionLock) isRefreshDecision()     {}
func (RefreshDecisionReuse) isRefreshDecision()    {}
func (RefreshDecisionExchange) isRefreshDecision() {}
func (RefreshDecisionRefused) isRefreshDecision()  {}

// RefreshDecisionOf is `refresh_decision`: decide what a refresher does.
// first is the login read before the lock; reread is the login read again
// once the destination lock is held (nil before it is). Only the reread may
// spend a refresh token: the first reading can be as old as the wait for the
// lock.
func RefreshDecisionOf(
	rule RefreshRule,
	first *GrantFacts,
	nowMs int64,
	admission RefreshAdmission,
	reread *GrantFacts,
) RefreshDecision {
	wait := func(facts *GrantFacts) RefreshDecision {
		dueAt, ok := RefreshDueAt(rule, facts)
		if !ok {
			return RefreshDecisionWait{}
		}
		return RefreshDecisionWait{DueAtMs: &dueAt}
	}
	if reread == nil {
		if !refreshDue(rule, first, nowMs) {
			// A caller that needs a usable token takes the login it read when
			// its access token serves, whether or not it can be refreshed and
			// whether or not it names an expiry.
			if rule.UseNow && first.accessUsable(nowMs) {
				return RefreshDecisionReuse{}
			}
			return wait(first)
		} else if first.refreshAlreadyRefused() {
			return RefreshDecisionRefused{}
		} else if admission == RefreshAdmissionDraining {
			return RefreshDecisionDefer{Reason: DeferReasonHandoffDraining}
		}
		return RefreshDecisionLock{}
	}
	locked := reread
	if !locked.Refreshable {
		// Another writer replaced the login with one that cannot be refreshed
		// (an access token alone). If it is usable it is what the caller was
		// waiting for; otherwise there is nothing here to renew.
		if refreshDue(rule, first, nowMs) && locked.accessUsable(nowMs) {
			return RefreshDecisionReuse{}
		}
		return RefreshDecisionWait{}
	} else if locked.Refusal == RefreshRefusalSuperseded {
		return RefreshDecisionReuse{}
	} else if refreshDue(rule, locked, nowMs) {
		if locked.refreshAlreadyRefused() {
			return RefreshDecisionRefused{}
		}
		return RefreshDecisionExchange{}
	} else if refreshDue(rule, first, nowMs) {
		return RefreshDecisionReuse{}
	}
	return wait(locked)
}

// ExchangeRenewed: whether a renewal left a new login: a child that reports
// failure after it persisted the new login still renewed it (the exchange
// spent the token), and one that reports success but left the same access
// token did not. beforeAccess is nil for Rust's None.
func ExchangeRenewed(beforeAccess *string, afterAccess string) bool {
	return beforeAccess == nil || *beforeAccess != afterAccess
}

// ---------------------------------------------------------------------------
// When the daemon looks again, and whose login it must keep renewed
// ---------------------------------------------------------------------------

// RenewalState is what the last check of one profile's login found, for
// RenewalWake.
//
//sumtype:decl
type RenewalState interface {
	isRenewalState()
}

// RenewalStateNotApplicable: the profile has no renewable login in this
// daemon: only a changed request can alter that.
type RenewalStateNotApplicable struct{}

// RenewalStateDue: the login becomes due at AtMs (epoch time).
type RenewalStateDue struct{ AtMs int64 }

// RenewalStateUnscheduled: no login or refresh token yet, no readable
// expiry, a deferral or a failed renewal.
type RenewalStateUnscheduled struct{}

func (RenewalStateNotApplicable) isRenewalState() {}
func (RenewalStateDue) isRenewalState()           {}
func (RenewalStateUnscheduled) isRenewalState()   {}

// RenewalWake is how long the renewal task sleeps before it reads the login
// again. False sleeps until the request changes. The wait never exceeds
// recheck, so a login replaced behind its back is seen within one interval.
func RenewalWake(state RenewalState, nowMs int64, recheck, minimum time.Duration) (time.Duration, bool) {
	switch state := state.(type) {
	case RenewalStateNotApplicable:
		return 0, false
	case RenewalStateDue:
		millis := max(SaturatingSubInt64(state.AtMs, nowMs), 0)
		var wait time.Duration
		if millis > math.MaxInt64/int64(time.Millisecond) {
			wait = time.Duration(math.MaxInt64)
		} else {
			wait = time.Duration(millis) * time.Millisecond
		}
		return min(max(wait, minimum), recheck), true
	case RenewalStateUnscheduled:
		return recheck, true
	}
	panic("unclassified renewal state")
}

// NeedsGrantTask: whether a profile needs the daemon's own grant-renewal
// task. Session copies of a Claude or Codex login hold no refresh token, so
// the grant must stay renewed while any such copy lives, whether or not the
// profile is enabled.
func NeedsGrantTask(kind HarnessKind, enabled, liveCopy bool) bool {
	return kind.CopiesOmitRefreshToken() && (enabled || liveCopy)
}

// ---------------------------------------------------------------------------
// Which locks guard a credential slot
// ---------------------------------------------------------------------------

// RefreshLockWait is how long a lock acquisition waits.
//
//sumtype:decl
type RefreshLockWait interface {
	isRefreshLockWait()
}

// RefreshLockWaitUnbounded: until the lock is free.
type RefreshLockWaitUnbounded struct{}

// RefreshLockWaitWithin: at most this long.
type RefreshLockWaitWithin struct{ Duration time.Duration }

// RefreshLockWaitShared: the caller's shared budget for every lock of the
// slot (Claude).
type RefreshLockWaitShared struct{}

func (RefreshLockWaitUnbounded) isRefreshLockWait() {}
func (RefreshLockWaitWithin) isRefreshLockWait()    {}
func (RefreshLockWaitShared) isRefreshLockWait()    {}

// LockStep is one lock Mjolnir takes on a slot.
//
//sumtype:decl
type LockStep interface {
	// Path is the lock's path.
	Path() string
	isLockStep()
}

// LockStepDirectory is a proper-lockfile directory lock.
type LockStepDirectory struct {
	path       string
	Wait       RefreshLockWait
	StaleAfter time.Duration
	Heartbeat  time.Duration
	// Sentinel is a file that must exist before the directory lock is taken,
	// whose parent is created too; nil when none.
	Sentinel *string
}

// LockStepOsFile is an OS advisory lock on a file.
type LockStepOsFile struct {
	path string
	Wait RefreshLockWait
}

func (s LockStepDirectory) Path() string { return s.path }
func (s LockStepOsFile) Path() string    { return s.path }
func (LockStepDirectory) isLockStep()    {}
func (LockStepOsFile) isLockStep()       {}

// NewLockStepDirectory builds a directory step.
func NewLockStepDirectory(path string, wait RefreshLockWait, staleAfter, heartbeat time.Duration, sentinel *string) LockStepDirectory {
	return LockStepDirectory{path: path, Wait: wait, StaleAfter: staleAfter, Heartbeat: heartbeat, Sentinel: sentinel}
}

// NewLockStepOsFile builds an OS-file step.
func NewLockStepOsFile(path string, wait RefreshLockWait) LockStepOsFile {
	return LockStepOsFile{path: path, Wait: wait}
}

// NativeLocking is what the native harness does about the slot's locks.
//
//sumtype:decl
type NativeLocking interface {
	isNativeLocking()
}

// NativeLockingNone: the harness never takes Mjolnir's locks, and none
// Mjolnir could take.
type NativeLockingNone struct{}

// NativeLockingSameLocks: the harness takes the same locks around its whole
// refresh, so a native refresh and Mjolnir's cannot overlap.
type NativeLockingSameLocks struct{}

// NativeLockingCommitOnly: the harness takes a different lock, and only while
// it commits the file: never during the token exchange, and not the sidecar
// lock Mjolnir's guard takes. Two processes can spend one refresh token.
// Codex 0.177.4 (`auth.json.lock`, `.agents/docs/login-model/codex-auth-behaviour.md`).
//
// Mjolnir takes this lock for every write it makes to the file
// (ReplaceCredentialFile), across the read, the decision and the rename only.
// A hold that runs long makes a native commit give up after Wait and drop a
// grant it already spent, which costs far more than the window the lock closes
// (#1839).
type NativeLockingCommitOnly struct {
	Lock string
	// Wait is how long the harness waits for the lock before it gives up and
	// drops the login it just obtained.
	Wait time.Duration
}

func (NativeLockingNone) isNativeLocking()       {}
func (NativeLockingSameLocks) isNativeLocking()  {}
func (NativeLockingCommitOnly) isNativeLocking() {}

// LockSpec is the locks of one credential slot.
type LockSpec struct {
	// Home is the directory that names the slot: every alias of one home
	// resolves to it, so every alias contends for the same locks.
	Home string
	// Steps are the locks Mjolnir takes, in the order it takes them.
	Steps  []LockStep
	Native NativeLocking
}

// codexCommitLockWait: Codex polls its commit lock every 10 ms for 5 s, then
// fails with "credential commit lock timed out" (`storage_commit.rs`, Codex
// 0.170.0).
const codexCommitLockWait = 5 * time.Second

// Kimi Code uses proper-lockfile on oauth/kimi-code (native stale: 5s).
// Preserve Mjolnir's existing 10s abandonment threshold and 1s heartbeat;
// frequent beats keep our live lease inside the CLI's shorter break window.
const (
	kimiLockHeartbeatInterval = 1 * time.Second
	kimiLockStaleAfter        = 10 * time.Second
	kimiLockWait              = 60 * time.Second
)

// LockSlot is the locks of the slot whose credential file sits in
// canonicalDir (the canonicalized directory of the marker).
func LockSlot(kind HarnessKind, canonicalDir string) (LockSpec, error) {
	dir := canonicalDir
	switch kind {
	case HarnessKindClaude:
		// Claude 2.1.312 takes these proper-lockfile directory locks in this
		// order during refresh (explicit auth login does not). Preserve the
		// refresh protocol's 60s stale / 5s heartbeat and Mjolnir's existing
		// shared acquisition budget.
		legacy := dir + ".lock"
		directory := func(path string) LockStep {
			return NewLockStepDirectory(path, RefreshLockWaitShared{}, 60*time.Second, 5*time.Second, nil)
		}
		return LockSpec{
			Steps: []LockStep{
				directory(filepath.Join(dir, ".oauth_refresh.lock")),
				directory(legacy),
			},
			Home:   dir,
			Native: NativeLockingSameLocks{},
		}, nil
	case HarnessKindKimi:
		// Kimi Code uses proper-lockfile on oauth/kimi-code (native stale:
		// 5s). Preserve Mjolnir's existing 10s abandonment threshold and 1s
		// heartbeat; frequent beats keep our live lease inside the CLI's
		// shorter break window.
		home := filepath.Dir(dir)
		if home == dir {
			return LockSpec{}, errors.New("Kimi credentials have no home")
		}
		oauth := filepath.Join(home, "oauth")
		sentinel := filepath.Join(oauth, "kimi-code")
		return LockSpec{
			Steps: []LockStep{NewLockStepDirectory(
				filepath.Join(oauth, "kimi-code.lock"),
				RefreshLockWaitWithin{Duration: kimiLockWait},
				kimiLockStaleAfter,
				kimiLockHeartbeatInterval,
				&sentinel,
			)},
			Home:   home,
			Native: NativeLockingSameLocks{},
		}, nil
	case HarnessKindMuse, HarnessKindMuseNative:
		// Muse serializes auth.json writes with an exclusive OS lock on
		// .auth.json.lock (native acquisition waits up to 5s). Preserve
		// Mjolnir's existing 10s acquisition budget.
		return LockSpec{
			Steps: []LockStep{NewLockStepOsFile(
				filepath.Join(dir, ".auth.json.lock"),
				RefreshLockWaitWithin{Duration: 10 * time.Second},
			)},
			Home:   dir,
			Native: NativeLockingSameLocks{},
		}, nil
	case HarnessKindCodex, HarnessKindGrok, HarnessKindAntigravity, HarnessKindOpenCode, HarnessKindDsh, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe:
		var native NativeLocking = NativeLockingNone{}
		if kind == HarnessKindCodex {
			native = NativeLockingCommitOnly{
				Lock: filepath.Join(dir, "auth.json.lock"),
				Wait: codexCommitLockWait,
			}
		}
		return LockSpec{
			Steps: []LockStep{NewLockStepOsFile(
				filepath.Join(dir, ".mj-auth.lock"),
				RefreshLockWaitUnbounded{},
			)},
			Home:   dir,
			Native: native,
		}, nil
	}
	panic("unclassified harness kind")
}
