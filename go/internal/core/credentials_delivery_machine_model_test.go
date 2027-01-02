// Port of mj-core/src/credentials/delivery_machine/model.rs.
//
// Bounded model of how a profile's login reaches its sessions, how a refusal
// of it is judged, and who retries a turn that failed on it. It runs under
// every ordering of renewals, daemon and worker crashes, lost replies,
// refusals, background leases, Move fences, close, park and wake.
//
// Every decision that production makes with the pure functions of the
// delivery machine is made here with the same functions: LoginStepOf after
// each reply, DesiredLogin, LockedEvidence and RefusalVerdict for a failed
// turn's evidence, RetryIntentOf and RetryOwner for the worker's retry,
// holdVerdict for a parent's wait on a child, and TargetAdmissionOf for
// whether a sync may use a session. RejectedLogins registers and confirms
// deliveries, remembers rejected installs and concludes reconciliations.
// The two install rules are
// InstallOutcomeOf. Mutants replace one decision with the defect a past fix
// removed, by feeding the production function the facts the defect used.
//
// The durable facts are the profile's login (canon), what each worker holds
// and its journal of the last failed turn. A daemon crash drops everything
// volatile: the published reading, the pass, the registry (deliveries, views,
// failures) and the in-flight requests. Workers survive it.
//
// Every request to a worker (CredentialState, InstallCredentials,
// ReadCredentials) goes through one in-flight slot per worker connection: the
// worker acts in one transition and its outcome, a success or a refusal, then
// sits in flight until a reply step delivers it or a lost-reply step or a
// crash drops it.
//
// Not modelled, and why: the renewal exchange itself (a renewal is an
// environment input that holds the native login lock for a window and then
// writes the new login: the refresh machine's model owns its protocol, and a
// spend whose result is lost ends in a sign-in-again state that no delivery
// can fix); what a harness does with a replaced file (an assumption the
// `claude_stripped_credentials.py` script pins); AWS, GitHub, skills and
// slopcop steps of the same pass; the stalled-filesystem fixtures of G3-10;
// the receipt harvest (the custody machine).

package core

import (
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"math/bits"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

const (
	ldS = 2
	// ldTicks is the passes the periodic tick may start after the last renewal
	// or daemon start.
	ldTicks uint8 = 1
)

// ldLogin is a login the model tracks: the generation of its access token,
// and whether it carries the refresh token. Generation 0 is no login.
type ldLogin struct {
	g       uint8
	refresh bool
}

type ldSnap = modelOpt[ldLogin]

func ldFull(g uint8) ldLogin { return ldLogin{g: g, refresh: true} }

// ldTokRef is the token's name: the model asks for it at every step.
func ldTokRef(g uint8) string { return "t" + strconv.Itoa(int(g)) }

func ldTok(g uint8) string { return ldTokRef(g) }

func ldGenOf(token string) uint8 {
	if len(token) < 2 || token[0] != 't' {
		panic("a model token")
	}
	g, err := strconv.Atoi(token[1:])
	if err != nil {
		panic("a model token")
	}
	return uint8(g)
}

type ldKindLogin struct {
	kind  HarnessKind
	login ldLogin
}

type ldKindSnap struct {
	kind HarnessKind
	snap ldSnap
}

type ldKindFingerprint struct {
	kind        HarnessKind
	fingerprint string
}

var (
	ldBytesCache    sync.Map
	ldSnapshotCache sync.Map
	ldLoginOfCache  sync.Map
)

// ldBytes is the bytes a harness of this kind stores for login. A copy
// without the refresh token is what production's own stripping makes of the
// full one. Memoised: the model asks for the same few logins at every step.
func ldBytes(kind HarnessKind, login ldLogin) []byte {
	key := ldKindLogin{kind, login}
	if cached, found := ldBytesCache.Load(key); found {
		return cached.([]byte)
	}
	bytes := ldLoginBytes(kind, login)
	ldBytesCache.Store(key, bytes)
	return bytes
}

func ldLoginBytes(kind HarnessKind, login ldLogin) []byte {
	var document map[string]any
	switch kind {
	case HarnessKindClaude:
		document = map[string]any{"claudeAiOauth": map[string]any{
			"accessToken":  fmt.Sprintf("a%d", login.g),
			"refreshToken": fmt.Sprintf("r%d", login.g),
			"expiresAt":    int64(login.g) * 10_000,
		}}
	case HarnessKindCodex:
		document = map[string]any{
			"tokens": map[string]any{
				"access_token":  fmt.Sprintf("a%d", login.g),
				"refresh_token": fmt.Sprintf("r%d", login.g),
			},
			"last_refresh": ldRFC3339(int64(login.g) * 1000),
		}
	case HarnessKindKimi:
		// The stand-in for a harness whose copies keep the refresh token.
		document = map[string]any{
			"access_token":  fmt.Sprintf("a%d", login.g),
			"refresh_token": fmt.Sprintf("r%d", login.g),
			"expires_at":    int64(login.g),
		}
	default:
		panic("a modelled harness")
	}
	full, err := json.Marshal(document)
	if err != nil {
		panic(fmt.Sprintf("a login serializes: %v", err))
	}
	if login.refresh {
		return full
	}
	return append([]byte(nil), CredentialCopyForHarness(kind, full)...)
}

func ldSnapshot(kind HarnessKind, snap ldSnap) CredentialSnapshot {
	key := ldKindSnap{kind, snap}
	if cached, found := ldSnapshotCache.Load(key); found {
		return cached.(CredentialSnapshot)
	}
	snapshot := CredentialSnapshotAbsent()
	if snap.ok {
		snapshot = CredentialSnapshotOf(kind, ldBytes(kind, snap.v))
	}
	ldSnapshotCache.Store(key, snapshot)
	return snapshot
}

// ldLoginOf is the login a snapshot is of, from what a worker's reply or
// LoginStepOf returns. The model's logins are few, so each is tried.
func ldLoginOf(kind HarnessKind, snap *CredentialSnapshot) ldSnap {
	if !snap.Present {
		return ldSnap{}
	}
	key := ldKindFingerprint{kind, snap.Fingerprint}
	if cached, found := ldLoginOfCache.Load(key); found {
		return cached.(ldSnap)
	}
	for g := uint8(1); g < 8; g++ {
		for _, refresh := range [2]bool{true, false} {
			login := ldLogin{g: g, refresh: refresh}
			candidate := ldSnapshot(kind, modelSome(login))
			if candidate.Equal(*snap) {
				found := modelSome(login)
				ldLoginOfCache.Store(key, found)
				return found
			}
		}
	}
	panic("a snapshot of a modelled login")
}

// ldDesired is what a worker keeps of a login: the pushed copy, as
// DesiredLogin makes it.
func ldDesired(kind HarnessKind, canon ldSnap) ldSnap {
	if !canon.ok {
		return ldSnap{}
	}
	return modelSome(ldLogin{g: canon.v.g, refresh: !kind.CopiesOmitRefreshToken()})
}

// ldIdentity uses model token names for Claude and Codex ChatGPT.
func ldIdentity(kind HarnessKind, snap ldSnap) LoginFingerprint {
	if !snap.ok {
		return nil
	}
	if kind.CopiesOmitRefreshToken() {
		return LoginFingerprintAccessToken{Value: ldTok(snap.v.g)}
	}
	return LoginFingerprintFile{Value: ldSnapshot(kind, ldDesired(kind, snap)).Fingerprint}
}

func ldFp(kind HarnessKind, snap ldSnap) string {
	if id := ldIdentity(kind, snap); id != nil {
		return id.Hash()
	}
	return ""
}

type ldMutant int

const (
	ldMutantNone ldMutant = iota
	// G3: does each session hold the current login?
	// c8d27f3c4, 93ec91caf: the admission ignores that a lifecycle owns the
	// session.
	ldMutantAdmissionIgnoresLifecycle
	// A lifecycle takes the session without waiting for a job that holds its
	// connection (stated reason: the lease wait is the actor's, not a
	// production decision).
	ldMutantLifecycleSkipsConnectionWait
	// 545334b22, 93ec91caf: a delivery refused while the connection is busy
	// is not woken when it frees.
	ldMutantNoWakeOnRelease
	// 092de4e59: a worker woken from park stages the login it had.
	ldMutantWakeKeepsStaleLogin
	// 403044ead: a push ends the delivery at once instead of waiting for the
	// worker to report the login.
	ldMutantConcludeOnPush
	// b7e1ba88c: registering a delivery ignores a report that arrived first.
	ldMutantRegistrationIgnoresView
	// c8d6236b7: a worker view that carries no login reads as "no
	// publication".
	ldMutantNoViewMeansNoPublication
	// LoginStepOf returns the session snapshot the loop already had, not the
	// one it decided against.
	ldMutantStaleRereadSession
	// DesiredLogin stops stripping the refresh token from Claude's copy.
	ldMutantDesiredKeepsRefreshToken
	// Adoption ends the job before it strips the legacy Claude copy.
	ldMutantPulledAfterAdoption
	// A step that failed (a refused install, a request that never reached the
	// worker) leaves the delivery pending instead of ending it.
	ldMutantFailedDeliveryStaysPending
	// A pass takes its targets from the channel, ahead of the publication the
	// registry judges its registration against (round 3 of the review).
	ldMutantPassReadsNewerPublication
	// An unreadable profile login replaces the delivery entry and with it the
	// saved rejected install.
	ldMutantUnreadableClearsMismatch
	// A new generation of the same target erases the rejection, as a
	// registration that replaces the whole entry does.
	ldMutantRegisterClearsRejection
	// The rejection is written only when the pass owns the delivery entry, at
	// its generation: the status rule applied to the evidence.
	ldMutantEvidenceNeedsGeneration
	// Re-registration during an install discards that install's read-back.
	ldMutantNewerEntryDropsEvidence
	// An unreadable login concludes only the pass's own entry: a session that
	// left the list and came back keeps its old pending entry.
	ldMutantUnreadableDoesNotRegister
	// A pass registers for a session it no longer holds when the registry has
	// no entry for it.
	ldMutantEmptyEntrySkipsTheRule
	// A pass changes a session's delivery entry whoever it belongs to.
	ldMutantSettleUnconditionally
	// #1837: the new profile's pass is never queued for a session that moved
	// to it (or skips it without settling), so the entry the old profile
	// registered stays.
	ldMutantSkipWithoutSettling
	// 7deb0633d: a publication under another profile does not count.
	ldMutantOtherProfileViewIgnored
	// 3df2924ed: a pass delivers the reading it already has, not the newest
	// stored login.
	ldMutantPassReusesStaleReading
	// 3df2924ed, de1ab8d83: the failed session is delivered, and judged
	// against, the reading its pass pinned, after another pass published a
	// newer one.
	ldMutantPinnedLoginDelivered
	// d8f21f06f: the worker installs what it is pushed, whatever it holds.
	ldMutantWorkerInstallsUnconditionally
	// G4: refused or only stale?
	// 1b0779596: no reconciliation concludes a refusal.
	ldMutantNoRefusalConcluded
	// 092de4e59: a delayed failure of an older token is judged against the
	// token it already is, not the profile's current one.
	ldMutantFailedTokenJudgedCurrent
	// fd3383852: an unlocked reading counts as evidence.
	ldMutantUnlockedEvidenceAccepted
	// 57d3fe21b, 8fe7bb3d6, c7ea999a1: the verdict is judged against the last
	// reading any pass took, when the result is taken in, not the pass's own.
	ldMutantSharedEvidenceSlot
	// G5: who retries?
	// ca2b5bf8b: the worker decides the retry only when an install lands.
	ldMutantRetryOnlyOnInstall
	// e552a4a27: any withdrawal ends the retry, even one before the prompt.
	ldMutantWithdrawalBeforePromptBlocksRetry
	// 1d399ac64: a restart continuation counts as newer input.
	ldMutantRestartCountsAsNewerInput
	// 052b22174: the submit gate ignores a steer that holds the queue.
	ldMutantGateIgnoresSteerHold
	// e4639b18a: the daemon predicts the worker's retry.
	ldMutantDaemonPredictsRetry
	ldMutantClaudeOnlyHold
	ldMutantRefuseUntriedToken
	// 34aa81bbf: the published intent is the submit gate's, not the durable
	// intent.
	ldMutantPublishIntentOnlyWhenGateOpen
	// 4dbd6d3d2: the held login and the retry intent are recorded from
	// different publications.
	ldMutantViewFieldsRecordedSeparately
	// 13b15a094, 092de4e59: the retry the worker owes is not read from its
	// view.
	ldMutantRetryOwedIgnored
)

var ldMutantNames = [...]string{
	"None", "AdmissionIgnoresLifecycle", "LifecycleSkipsConnectionWait", "NoWakeOnRelease",
	"WakeKeepsStaleLogin", "ConcludeOnPush", "RegistrationIgnoresView",
	"NoViewMeansNoPublication", "StaleRereadSession", "DesiredKeepsRefreshToken", "PulledAfterAdoption",
	"FailedDeliveryStaysPending", "PassReadsNewerPublication", "UnreadableClearsMismatch",
	"RegisterClearsRejection", "EvidenceNeedsGeneration", "NewerEntryDropsEvidence", "UnreadableDoesNotRegister",
	"EmptyEntrySkipsTheRule", "SettleUnconditionally", "SkipWithoutSettling",
	"OtherProfileViewIgnored", "PassReusesStaleReading", "PinnedLoginDelivered",
	"WorkerInstallsUnconditionally", "NoRefusalConcluded", "FailedTokenJudgedCurrent",
	"UnlockedEvidenceAccepted", "SharedEvidenceSlot", "RetryOnlyOnInstall",
	"WithdrawalBeforePromptBlocksRetry", "RestartCountsAsNewerInput", "GateIgnoresSteerHold",
	"DaemonPredictsRetry", "ClaudeOnlyHold", "RefuseUntriedToken", "PublishIntentOnlyWhenGateOpen", "ViewFieldsRecordedSeparately",
	"RetryOwedIgnored",
}

func (m ldMutant) String() string { return ldMutantNames[m] }

// ldMember is whose target list a session is in, as a publication of the
// targets says.
type ldMember uint8

const (
	// ldMemberThis: this profile's.
	ldMemberThis ldMember = iota
	// ldMemberOther: another profile's, one that syncs no login file.
	ldMemberOther
	// ldMemberNeither: in no list.
	ldMemberNeither
)

type ldLife uint8

const (
	ldLifeLive ldLife = iota
	ldLifeParked
	// ldLifeMoved: now under another profile, one that syncs no login file:
	// nothing of this profile's pass reaches it, and the other profile's pass
	// settles its delivery entry.
	ldLifeMoved
	ldLifeClosed
)

type ldOp uint8

const (
	ldOpNone ldOp = iota
	// ldOpFence: an in-place Move holds the staged credentials.
	ldOpFence
	ldOpClose
)

// ldTurn is Idle (the zero value) or Running(token).
type ldTurn struct {
	running bool
	token   uint8
}

// ldFailed is the worker's journal of its last failed turn.
type ldFailed struct {
	token    uint8
	accepted uint8
	terminal uint8
}

type ldWorker struct {
	life ldLife
	op   ldOp
	// alive: the worker is connected.
	alive bool
	// leased: background work (a recovery copy, a review) holds the
	// connection.
	leased      bool
	held        ldSnap
	turn        ldTurn
	ordinal     uint8
	lastPrompt  uint8
	failed      modelOpt[ldFailed]
	withdrawn   modelOpt[uint8]
	hold        bool
	retried     uint8
	installedSF bool
	restarted   bool
	// alterNext: the next install does not take.
	alterNext bool
}

// ldPair is Rust's (u8, u8).
type ldPair struct{ a, b uint8 }

type ldReading struct {
	login  ldSnap
	locked bool
	// cause is the failure whose pass took it.
	cause modelOpt[ldPair]
	// error: the profile's login could not be read.
	error bool
}

type ldTriggerKind uint8

const (
	ldTriggerTick ldTriggerKind = iota
	ldTriggerCause
	ldTriggerWake
	ldTriggerPulled
	ldTriggerRenewed
)

// ldTrigger is Trigger: Cause and Wake carry a session index.
type ldTrigger struct {
	kind ldTriggerKind
	i    uint8
}

type ldOutcome struct {
	token modelOpt[uint8]
	// basis is the reading the token was taken from.
	basis     modelOpt[ldReading]
	unchanged modelOpt[ldSnap]
	pushed    bool
	pulled    bool
	failed    bool
	// superseded: another pass had published a newer login when the job
	// started.
	superseded bool
}

type ldPass struct {
	trigger      ldTrigger
	pinned       modelOpt[ldReading]
	causeOrdinal uint8
	outcome      modelOpt[ldOutcome]
	// targets are the sessions the pass took from the published list when it
	// started.
	targets [ldS]bool
	// stamps is each target's generation, as the publication the pass took it
	// from says.
	stamps [ldS]uint8
	// registered: the pass has read the login and registered its deliveries.
	registered bool
}

var (
	ldPending        LoginDeliveryState = LoginDeliveryStatePending{}
	ldConcluded      LoginDeliveryState = LoginDeliveryStateConcluded{}
	ldConfirmedState                    = loginDeliveryStateWorkerHoldsCurrentLogin()
)

type ldView struct {
	held    modelOpt[uint8]
	intent  modelOpt[uint8]
	through uint8
	moved   bool
}

type ldConclKind uint8

const (
	ldConclRefused ldConclKind = iota
	ldConclDelivered
	ldConclRenewed
	ldConclUnrefused
)

type ldConcl struct {
	kind    ldConclKind
	g       uint8 // Refused
	renewed bool  // Delivered
}

type ldFailure struct {
	token   uint8
	ordinal uint8
	concl   modelOpt[ldConcl]
}

type ldNext uint8

const (
	ldNextState ldNext = iota
	ldNextPush
	ldNextPull
)

type ldJPhaseKind uint8

const (
	ldJIdle ldJPhaseKind = iota
	ldJQueued
	// ldJReady: the decision is made; the next request is to be sent.
	ldJReady
	// ldJWaiting: a request is in flight.
	ldJWaiting
)

type ldJPhase struct {
	kind ldJPhaseKind
	next ldNext
}

type ldJob struct {
	phase ldJPhase
	// pass is the pass whose job this is.
	pass       uint8
	cur        ldReading
	sess       ldSnap
	unchanged  bool
	pulled     bool
	reqFp      string
	evidence   modelOpt[uint8]
	superseded bool
	// rereads is how many times LoginStepOf sent the job round again.
	rereads uint8
}

var ldIdleJob = ldJob{unchanged: true}

type ldReport uint8

const (
	ldReportNone ldReport = iota
	ldReportDeferred
	ldReportFailed
	ldReportDone
)

type ldDaemon struct {
	published modelOpt[ldReading]
	// passes of the profile that run at once: the coordinator spawns each
	// queued pass as its own task.
	passes [2]modelOpt[ldPass]
	// stamp is each session's target generation in the consumed publication,
	// the one copy the registry judges every change against.
	stamp [ldS]uint8
	// retargeted: the newest publication changed this session's target in
	// place, rather than dropping the session from the list or adding it
	// back.
	retargeted [ldS]bool
	// channel is the newest published generation: the channel, ahead of the
	// consumed one while the coordinator has not yet consumed it.
	channel [ldS]uint8
	// member is whose list each session is in, in the consumed publication
	// and in the newest one, as the lifecycle left it when each was
	// published.
	member        [ldS]ldMember
	channelMember [ldS]ldMember
	// waiting is a pass's job that waits for the session's previous job (the
	// session's deliveries run one at a time).
	waiting [ldS]modelOpt[uint8]
	ticks   uint8
	owed    [ldS]bool
	wake    [ldS]bool
	pulled  bool
	syncNow bool
	// Registry entries are immutable snapshots. Each transition edits a private copy.
	delivery  [ldS]*loginDelivery
	rejection [ldS]*installRejection
	// valued is the generations at which a session's target took a new value
	// (bit n is generation n); a target that left and came back keeps its
	// value.
	valued       [ldS]uint16
	view         [ldS]modelOpt[ldView]
	failure      [ldS]modelOpt[ldFailure]
	pendingCause [ldS]bool
	jobs         [ldS]ldJob
	reported     [ldS]ldReport
	// refusal is the registry's record of a refused profile login.
	refusal modelOpt[uint8]
	// lockedSlot is the last reading any pass took, for SharedEvidenceSlot.
	lockedSlot modelOpt[ldReading]
	// toConclude is a finished pass's result, on its way to the registry.
	toConclude [ldS]modelOpt[ldPass]
}

type ldFlight struct {
	next    ldNext
	refused bool
	snap    ldSnap
	// A newer generation registered after this push was sent.
	reregistered bool
}

type ldBudget struct {
	crash, workerCrash, lost, refuse, renew, revoke, turns, withdraw, configure, hold uint8
	leases, ops, moves, parks, refresh, alter, unreadable, retarget                   uint8
	// flicker: publications that leave a session out of the target list and
	// put it back with the same target.
	flicker uint8
}

// ldFaults is the environment faults every scenario allows, and no other
// action. A scenario switches on what it needs and may raise a fault, never
// lower one: InitStates refuses a model that does.
func ldFaults() ldBudget {
	return ldBudget{crash: 1, workerCrash: 1, lost: 1}
}

// ldEvents is what went wrong, and which replies were lost. Only the facts a
// property cannot read from the state itself; a witness is a predicate on
// the state.
type ldEvents struct {
	// lost: one bit per request kind and outcome whose reply was lost.
	lost                         uint8
	sentWhileUnavailable         bool
	regressed                    bool
	falseConfirmation            bool
	refusedWithoutEvidence       bool
	refusedUntriedToken          bool
	refusedAReplacedLogin        bool
	retriedIntoBusy              bool
	staleWake                    bool
	jobLooped                    bool
	introducedRefreshToken       bool
	skippedStripPush             bool
	registeredForADepartedTarget bool
	repeatedRejectedInstall      bool
	lateReplyRejectionRemembered bool
	// rejected is the login a worker rejected, as it read back, and the value
	// of the session's target when it did, while the daemon that learned of it
	// still runs.
	rejected modelOpt[ldRejected]
}

type ldRejected struct {
	fp       string
	readBack ldSnap
	value    uint8
}

type ldState struct {
	canon     ldSnap
	validFrom uint8
	renewing  bool
	// unreadable: the profile's login cannot be read.
	unreadable bool
	daemon     ldDaemon
	workers    [ldS]ldWorker
	flights    [ldS]modelOpt[ldFlight]
	budget     ldBudget
	ev         ldEvents
}

type ldActionKind uint8

const (
	// ldActStart: a pass starts. The flag says the read took the native login
	// lock.
	ldActStart ldActionKind = iota
	// ldActRegister: a pass reads the login and registers its deliveries.
	ldActRegister
	// ldActOtherPass: the profile a session moved to registers a delivery for
	// it.
	ldActOtherPass
	ldActJobStart
	// ldActSend: the job sends its next request; the flag says the worker
	// refuses it.
	ldActSend
	ldActDeliver
	ldActLose
	ldActPublish
	ldActAccept
	// ldActConclude: the registry takes in a finished pass's result.
	ldActConclude
	ldActTurnStart
	ldActTurnEnd
	ldActRetry
	ldActWithdraw
	ldActConfigure
	ldActHoldOn
	ldActHoldOff
	ldActWorkerRefresh
	// ldActAlterInstall: the worker's next install does not take.
	ldActAlterInstall
	// ldActRetarget: the session's target changes within the profile (its
	// configuration or route is published anew).
	ldActRetarget
	// ldActListLeave: a publication leaves the session out of the target list;
	// the one that puts it back, with the same target, follows.
	ldActListLeave
	ldActListReturn
	// ldActConsume: the coordinator consumes the newest publication of a
	// session's target.
	ldActConsume
	// ldActLoginUnreadable: the profile's login cannot be read, or can be
	// again.
	ldActLoginUnreadable
	ldActLoginReadable
	ldActLeaseBegin
	ldActLeaseEnd
	ldActOpBegin
	ldActOpEnd
	ldActPark
	ldActWake
	ldActRenewBegin
	ldActRenewEnd
	ldActRevoke
	ldActWorkerCrash
	ldActWorkerRecover
	ldActDaemonCrash
)

var ldActionNames = [...]string{
	"Start", "Register", "OtherPass", "JobStart", "Send", "Deliver", "Lose", "Publish",
	"Accept", "Conclude", "TurnStart", "TurnEnd", "Retry", "Withdraw", "Configure",
	"HoldOn", "HoldOff", "WorkerRefresh", "AlterInstall", "Retarget", "ListLeave",
	"ListReturn", "Consume", "LoginUnreadable", "LoginReadable", "LeaseBegin",
	"LeaseEnd", "OpBegin", "OpEnd", "Park", "Wake", "RenewBegin", "RenewEnd", "Revoke",
	"WorkerCrash", "WorkerRecover", "DaemonCrash",
}

// ldAction is Action: i is the session index (or the pass slot), flag the
// locked or refuse or moved flag, trigger and op the other payloads.
type ldAction struct {
	kind    ldActionKind
	i       int
	flag    bool
	trigger ldTrigger
	op      ldOp
}

func (a ldAction) String() string {
	name := ldActionNames[a.kind]
	switch a.kind {
	case ldActStart:
		return fmt.Sprintf("%s(%v, %v)", name, a.trigger, a.flag)
	case ldActSend, ldActOpEnd:
		return fmt.Sprintf("%s(%d, %v)", name, a.i, a.flag)
	case ldActOpBegin:
		return fmt.Sprintf("%s(%d, %d)", name, a.i, a.op)
	case ldActRegister, ldActOtherPass, ldActJobStart, ldActDeliver, ldActLose, ldActPublish,
		ldActAccept, ldActConclude, ldActTurnStart, ldActTurnEnd, ldActRetry, ldActWithdraw,
		ldActConfigure, ldActHoldOn, ldActHoldOff, ldActWorkerRefresh, ldActAlterInstall,
		ldActRetarget, ldActListLeave, ldActListReturn, ldActConsume, ldActLeaseBegin,
		ldActLeaseEnd, ldActPark, ldActWake, ldActWorkerCrash, ldActWorkerRecover:
		return fmt.Sprintf("%s(%d)", name, a.i)
	case ldActLoginUnreadable, ldActLoginReadable, ldActRenewBegin, ldActRenewEnd,
		ldActRevoke, ldActDaemonCrash:
	}
	return name
}

type ldDelivery struct {
	mutant   ldMutant
	kind     HarnessKind
	sessions int
	// faulty is how many sessions the per-session faults and lifecycle
	// actions may reach. The sessions of a scenario are identical, so a fault
	// on the first stands for a fault on any; the daemon's own crash reaches
	// all.
	faulty int
	// faultySecond: the per-session faults reach the second session only.
	faultySecond bool
	// validFrom is the oldest access token the provider still accepts at the
	// start.
	validFrom uint8
	// ticks: periodic passes after a renewal or a daemon start.
	ticks uint8
	// lagging: the coordinator consumes a publication after it appears: a
	// pass can take its targets while the channel is ahead of the consumed
	// copy.
	lagging bool
	// maxPasses is how many passes of the profile may run at once.
	maxPasses int
	// splitStart: a pass takes its targets when it starts and registers its
	// deliveries after reading the login: a separate step, in which the
	// session can move.
	splitStart bool
	// qRegisters: the profile a session moves to registers a pending delivery
	// for it.
	qRegisters bool
	// renewing: a renewal is already running at the start: the provider has
	// rotated the token and the new login is not yet written.
	renewing bool
	// failedAtStart: the first session's turn already failed on token 1,
	// which the daemon has not yet heard of.
	failedAtStart    bool
	cancelledAtStart bool
	// canon is the profile's login at the start.
	canon ldSnap
	// held is what each worker holds at the start.
	held   [ldS]ldSnap
	budget ldBudget
}

type ldScenarioFn func(ldMutant) ldDelivery

func ldScenario(
	mutant ldMutant,
	kind HarnessKind,
	sessions int,
	canon ldSnap,
	held [ldS]ldSnap,
	actions func(*ldBudget),
) ldDelivery {
	budget := ldFaults()
	actions(&budget)
	return ldDelivery{
		mutant:    mutant,
		kind:      kind,
		sessions:  sessions,
		faulty:    sessions,
		validFrom: 1,
		maxPasses: 1,
		ticks:     ldTicks,
		canon:     canon,
		held:      held,
		budget:    budget,
	}
}

func (m ldDelivery) midRenewal() ldDelivery {
	m.renewing = true
	m.validFrom = 2
	return m
}

func (m ldDelivery) failedTurn() ldDelivery {
	m.failedAtStart = true
	return m
}

// cancelled: the person cancelled after the failure, so the worker owes no
// retry.
func (m ldDelivery) cancelled() ldDelivery {
	m.cancelledAtStart = true
	return m
}

func (m ldDelivery) splitRegistration() ldDelivery {
	m.splitStart = true
	m.qRegisters = true
	return m
}

func (m ldDelivery) laggingConsume() ldDelivery {
	m.lagging = true
	return m
}

func (m ldDelivery) withTicks(ticks uint8) ldDelivery {
	m.ticks = ticks
	return m
}

func (m ldDelivery) overlapping() ldDelivery {
	m.maxPasses = 2
	return m
}

func (m ldDelivery) onlySecondFaulty() ldDelivery {
	m.faultySecond = true
	return m
}

func (m ldDelivery) faultOn(i int) bool {
	if m.faultySecond {
		return i == 1
	}
	return i < m.faulty
}

func (m ldDelivery) onlyFirstFaulty() ldDelivery {
	m.faulty = 1
	return m
}

// renewed: the profile already holds a renewed login the provider requires;
// the session still holds the old one.
func (m ldDelivery) renewed() ldDelivery {
	m.canon = modelSome(ldFull(2))
	m.validFrom = 2
	return m
}

func ldStripped(g uint8) ldSnap { return modelSome(ldLogin{g: g}) }

// ldClaude starts the profile at generation 1 with the given session copies.
func ldClaude(mutant ldMutant, sessions int, held [ldS]ldSnap, actions func(*ldBudget)) ldDelivery {
	return ldScenario(mutant, HarnessKindClaude, sessions, modelSome(ldFull(1)), held, actions)
}

var ldOneStripped = [ldS]ldSnap{ldStripped(1), {}}
var ldTwoStripped = [ldS]ldSnap{ldStripped(1), ldStripped(1)}

// ldRenewal: a renewal reaches one session: push, lost replies, deferral
// behind a lease, wake on release, refusals, crashes of either side.
func ldRenewal(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.renew = 1
		b.leases = 1
		b.refuse = 1
	})
}

// ldOverlap: two passes of the profile run at once: the periodic pass is
// still delivering when a renewal's pass and a failure's pass start, so the
// published reading changes under a pass.
func ldOverlap(mutant ldMutant) ldDelivery {
	model := ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.renew = 1
	}).failedTurn().cancelled().overlapping()
	// The provider refuses the profile's current login.
	model.validFrom = 2
	return model
}

// ldReturnUnreadable: a session with a pending delivery is left out of the
// target list (a fence holds it), returns with the same target at a new
// generation, and a pass cannot read the profile's login.
func ldReturnUnreadable(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.ops = 1
		b.unreadable = 1
	}).renewed()
}

// ldStalePass: a session moves to another profile while a pass of this one,
// which took the session as a target, is still reading the login. The other
// profile has registered its own delivery by the time the pass registers.
func ldStalePass(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.ops = 1
		b.moves = 1
	}).renewed().splitRegistration()
}

// ldLaggingMembership: a session moves to another profile, or is parked,
// while the coordinator has not yet consumed the publication that says so and
// a pass that took the session as a target registers: membership, profile
// and generation are the consumed publication's.
func ldLaggingMembership(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.ops = 1
		b.moves = 1
		b.parks = 1
	}).renewed().splitRegistration().laggingConsume()
}

// ldMismatch: the worker's install does not take, and a pass cannot read the
// profile's login before the next one can.
func ldMismatch(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.alter = 1
		b.unreadable = 1
	}).renewed().withTicks(3)
}

// ldReturningRejection: a session leaves the target list while the worker's
// install does not take, and returns with the same target at a new
// generation: what the worker read back is still the evidence, and the login
// is not sent again.
func ldReturningRejection(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.alter = 1
		b.ops = 1
	}).renewed().withTicks(3)
}

// ldReturningInFlight: a publication drops the session from the target list
// and puts it back unchanged while an install is in flight, so the returning
// pass registers its new generation before the old install's reply arrives,
// or the reply arrives while the session is out of the list.
func ldReturningInFlight(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.alter = 1
		b.flicker = 1
	}).renewed().splitRegistration().overlapping().withTicks(2)
}

// ldLagging: a session's target is published anew while the worker's install
// does not take and the coordinator has not yet consumed the publication:
// passes that start in the gap register and record against the consumed
// copy.
func ldLagging(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.alter = 1
		b.retarget = 1
	}).renewed().laggingConsume().withTicks(3)
}

// ldFanout: a renewal fans out to two sessions that are reconciled
// concurrently, each on its own connection.
func ldFanout(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 2, ldTwoStripped, func(b *ldBudget) {
		b.renew = 1
	}).onlyFirstFaulty()
}

// ldFanoutSecond: the same, with the faults on the second session: the first
// is healthy and its delivery runs beside the second's failures.
func ldFanoutSecond(mutant ldMutant) ldDelivery {
	return ldFanout(mutant).onlySecondFaulty()
}

// ldLifecycle: a Move fence, close, park and wake around a renewal.
func ldLifecycle(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.renew = 1
		b.ops = 1
		b.moves = 1
		b.parks = 1
	})
}

// ldFailure: a turn fails on a renewed token: evidence, retry, and the
// parent's wait on its child.
func ldFailureScenario(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.turns = 1
		b.hold = 1
	}).renewed()
}

// ldRefusal: the provider refuses the current login and two sessions fail on
// it.
func ldRefusal(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 2, ldTwoStripped, func(b *ldBudget) {
		b.revoke = 1
		b.turns = 1
	}).onlyFirstFaulty()
}

// ldEvidence: a turn fails while a renewal holds the native lock: the pass
// cannot judge the failed token against a reading taken under it.
func ldEvidence(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(*ldBudget) {}).midRenewal().failedTurn().cancelled()
}

// ldProfileMove: a session moves to another profile after its turn failed.
func ldProfileMove(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.ops = 1
		b.moves = 1
	}).renewed().failedTurn().cancelled()
}

// ldWithdrawal: the worker's journal decides whether it still owes a retry.
func ldWithdrawal(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.turns = 1
		b.withdraw = 1
	}).renewed()
}

// ldConfigure: a control command before the failed prompt does not withdraw
// its retry.
func ldConfigure(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, ldOneStripped, func(b *ldBudget) {
		b.turns = 1
		b.configure = 1
	}).renewed()
}

// ldPull: a harness that keeps its refresh token refreshes in the session;
// the daemon pulls it back and fans it out.
func ldPull(mutant ldMutant) ldDelivery {
	full := modelSome(ldFull(1))
	return ldScenario(mutant, HarnessKindKimi, 2, full, [ldS]ldSnap{full, full}, func(b *ldBudget) {
		b.refresh = 1
	}).onlyFirstFaulty()
}

// An older Claude worker still holds a refresh token and has renewed first.
func ldLegacyClaude(mutant ldMutant) ldDelivery {
	return ldClaude(mutant, 1, [ldS]ldSnap{modelSome(ldFull(2))}, func(*ldBudget) {})
}

// ldRace: a harness refreshes in the session while the daemon pushes it a
// renewed login.
func ldRace(mutant ldMutant) ldDelivery {
	full := modelSome(ldFull(1))
	return ldScenario(mutant, HarnessKindKimi, 1, full, [ldS]ldSnap{full, {}}, func(b *ldBudget) {
		b.refresh = 1
		b.renew = 1
	})
}

func ldSid(index int) string { return fmt.Sprintf("s%d", index) }

func ldLostBit(next ldNext, refused bool) uint8 {
	var kind uint8
	switch next {
	case ldNextState:
		kind = 0
	case ldNextPush:
		kind = 1
	case ldNextPull:
		kind = 2
	}
	if refused {
		kind += 3
	}
	return 1 << kind
}

// ldFinish is how a job ends: Failed, or Done(end).
type ldFinish struct {
	failed bool
	end    LoginEnd
}

func ldWorkerAt(held ldSnap) ldWorker {
	return ldWorker{life: ldLifeLive, op: ldOpNone, alive: true, held: held}
}

func ldU64(value uint8) *uint64 {
	wide := uint64(value)
	return &wide
}

// intent is what the worker's journal says it owes, as the worker decides
// it. With faithful unset, the mutant's input is fed instead.
func (m ldDelivery) intent(w *ldWorker, faithful bool) modelOpt[ldPair] {
	mutant := m.mutant
	if faithful {
		mutant = ldMutantNone
	}
	var completion *CompletionFacts
	if w.failed.ok {
		failed := w.failed.v
		token := ldTokRef(failed.token)
		accepted := uint64(failed.accepted)
		if mutant == ldMutantWithdrawalBeforePromptBlocksRetry {
			accepted = 0
		}
		prompt := uint64(w.lastPrompt)
		if mutant == ldMutantRestartCountsAsNewerInput && w.restarted {
			prompt = uint64(w.lastPrompt) + 1
		}
		completion = &CompletionFacts{
			TerminalOrdinal:             ldU64(failed.terminal),
			AcceptedOrdinal:             accepted,
			LatestPromptAcceptedOrdinal: &prompt,
			AuthFailureToken:            &token,
		}
		if w.withdrawn.ok {
			completion.WithdrawnOrdinal = ldU64(w.withdrawn.v)
		}
	}
	record := RetryIntentOf(&IntentFacts{
		CopiesOmitRefreshToken: m.kind.CopiesOmitRefreshToken(),
		WithdrawnByState:       false,
		Completion:             completion,
	})
	if record == nil {
		return modelOpt[ldPair]{}
	}
	if record.Ordinal > 255 {
		panic("a small ordinal")
	}
	return modelSome(ldPair{uint8(record.Ordinal), ldGenOf(record.Rejected)})
}

func (m ldDelivery) gateOpen(w *ldWorker, faithful bool) bool {
	mutant := m.mutant
	if faithful {
		mutant = ldMutantNone
	}
	return !w.turn.running && (!w.hold || mutant == ldMutantGateIgnoresSteerHold)
}

func (m ldDelivery) retry(w *ldWorker, faithful bool) RetryDecision {
	intent := m.intent(w, faithful)
	if !intent.ok {
		return RetryDecisionNoIntent
	}
	ordinal := intent.v.a
	token := ""
	if w.failed.ok {
		token = ldTokRef(w.failed.v.token)
	}
	var heldG uint8
	if w.held.ok {
		heldG = w.held.v.g
	}
	return RetryOwner(&RetryFacts{
		Intent:   &RetryIntentRecord{Ordinal: uint64(ordinal), Rejected: token},
		Expected: uint64(ordinal),
		Held:     ldTokRef(heldG),
		GateOpen: m.gateOpen(w, faithful),
	})
}

// retryEnabled is whether the worker evaluates its retry now: it does after
// every event that can change the answer, except in the mutant that only
// looks when an install lands.
func (m ldDelivery) retryEnabled(w *ldWorker) bool {
	return w.alive &&
		w.life == ldLifeLive &&
		m.retry(w, false) == RetryDecisionSubmit &&
		(m.mutant != ldMutantRetryOnlyOnInstall || w.installedSF)
}

// publication is what the worker publishes to the daemon.
func (m ldDelivery) publication(w *ldWorker) ldView {
	intent := m.intent(w, false)
	view := ldView{through: w.ordinal, moved: w.life == ldLifeMoved}
	if w.held.ok {
		view.held = modelSome(w.held.v.g)
	}
	if intent.ok && !(m.mutant == ldMutantPublishIntentOnlyWhenGateOpen && !m.gateOpen(w, true)) {
		view.intent = modelSome(intent.v.b)
	}
	return view
}

// needsAttention is whether a periodic pass would do anything: a session
// holds less than the profile, a delivery is still pending, or a failure is
// unjudged. A pass over a settled profile changes nothing the model
// observes.
func (m ldDelivery) needsAttention(s *ldState) bool {
	for i := 0; i < m.sessions; i++ {
		w := &s.workers[i]
		if w.alive && w.life == ldLifeLive && s.canon.ok && w.held != ldDesired(m.kind, s.canon) {
			return true
		}
		if d := s.daemon.delivery[i]; d != nil && d.state == ldPending {
			return true
		}
		if f := s.daemon.failure[i]; f.ok && !f.v.concl.ok {
			return true
		}
		if s.daemon.delivery[i] == nil && w.alive && w.life == ldLifeLive {
			return true
		}
	}
	return false
}

// recorded is what the registry keeps when the worker publishes view.
func (m ldDelivery) recorded(old modelOpt[ldView], view ldView) ldView {
	if m.mutant == ldMutantViewFieldsRecordedSeparately && old.ok && !view.intent.ok {
		view.intent = old.v.intent
	}
	return view
}

func (m ldDelivery) publishes(w *ldWorker) bool {
	return w.alive && (w.life == ldLifeLive || w.life == ldLifeMoved)
}

// busy: the connection is not available to a sync: background work holds it,
// or the worker is not connected.
func (m ldDelivery) busy(w *ldWorker) bool { return w.leased || !w.alive }

func ldHoldsConnection(job *ldJob) bool {
	return job.phase.kind == ldJReady || job.phase.kind == ldJWaiting
}

// A pass keeps the target value it read, even when its generation has
// since left the list. ProfileHome distinguishes in-place retargets.
func (m ldDelivery) passTarget(s *ldState, i int, owner ldMember, stamp uint8) PassTarget {
	target := CredentialSyncTarget{
		SessionID: ldSid(i), ProfileID: "p", Harness: m.kind,
		ProfileHome: strconv.Itoa(int(m.valueAt(s, i, stamp))),
	}
	if owner == ldMemberOther {
		target.ProfileID = "q"
	}
	return PassTarget{Target: &target, Generation: uint64(stamp)}
}

func (m ldDelivery) heldFingerprint(view ldView) *string {
	if !view.held.ok {
		return nil
	}
	fp := ldFp(m.kind, modelSome(ldFull(view.held.v)))
	return &fp
}

func (m ldDelivery) observe(r *RejectedLogins, i int, view ldView) {
	profile := "p"
	if view.moved {
		profile = "q"
	}
	r.ObserveWorker(profile, ldSid(i), &WorkerPublication{Held: m.heldFingerprint(view)})
}

// registry reconstructs just this session at a decision boundary. Restore
// the last publication before the entry so it cannot confirm it twice.
func (m ldDelivery) registry(s *ldState, i int) *RejectedLogins {
	d := &s.daemon
	id := ldSid(i)
	r := &RejectedLogins{}
	if view := d.view[i]; view.ok && m.mutant != ldMutantRegistrationIgnoresView {
		m.observe(r, i, view.v)
	}
	if entry := d.delivery[i]; entry != nil {
		snapshot := *entry
		r.deliveries = map[string]*loginDelivery{id: &snapshot}
	}
	if rejection := d.rejection[i]; rejection != nil {
		snapshot := *rejection
		r.rejections = map[string]*installRejection{id: &snapshot}
	}
	if m.mutant != ldMutantSettleUnconditionally &&
		!(m.mutant == ldMutantEmptyEntrySkipsTheRule && d.delivery[i] == nil) {
		var targets []CredentialSyncTarget
		if d.member[i] != ldMemberNeither {
			targets = []CredentialSyncTarget{*m.passTarget(s, i, d.member[i], d.stamp[i]).Target}
		}
		stamp := uint64(d.stamp[i])
		r.published = stampedTargetPublication(stamp, targets, func(*CredentialSyncTarget) uint64 { return stamp })
	}
	return r
}

func (m ldDelivery) saveRegistry(s *ldState, i int, r *RejectedLogins) {
	id := ldSid(i)
	entry := r.deliveries[id]
	prev := s.daemon.delivery[i]
	if entry != nil && entry.state == ldConfirmedState &&
		(prev == nil || prev.state != ldConfirmedState || prev.fingerprint != entry.fingerprint) {
		view := s.daemon.view[i]
		held := m.heldFingerprint(view.v)
		if !view.ok || view.v.moved || held == nil || *held != entry.fingerprint {
			s.ev.falseConfirmation = true
		}
	}
	s.daemon.delivery[i] = entry
	s.daemon.rejection[i] = r.rejections[id]
}

func (m ldDelivery) endDelivery(s *ldState, i int, requested string, passStamp uint8) {
	if requested != "" && s.daemon.published.ok && ldFp(m.kind, s.daemon.published.v.login) == requested {
		r := m.registry(s, i)
		r.EndDelivery(m.passTarget(s, i, ldMemberThis, passStamp), &requested, requested, "")
		m.saveRegistry(s, i, r)
	}
}

func (m ldDelivery) beginDelivery(s *ldState, i int, stamp uint8) {
	if !s.daemon.published.ok {
		return
	}
	r := m.registry(s, i)
	pass := m.passTarget(s, i, ldMemberThis, stamp)
	id := pass.Target.SessionID
	before := r.deliveries[id]
	reading := s.daemon.published.v
	if reading.error {
		switch m.mutant {
		case ldMutantUnreadableClearsMismatch:
			r.SettleDelivery(pass, "")
		case ldMutantUnreadableDoesNotRegister:
			r.EndDelivery(pass, nil, "", "")
		default:
			r.UnreadableDelivery(pass, "")
		}
	} else if fp := ldFp(m.kind, reading.login); fp != "" {
		if m.mutant == ldMutantRegisterClearsRejection && before != nil && before.generation != pass.Generation {
			delete(r.rejections, id)
		}
		r.StartDelivery(pass, fp, fp)
	}
	entry := r.deliveries[id]
	if s.daemon.member[i] != ldMemberThis && entry != before {
		s.ev.registeredForADepartedTarget = true
	}
	// Keep the ordering on this request so a lost reply cannot count
	// toward a later install's witness.
	if f := &s.flights[i]; f.ok && f.v.next == ldNextPush && entry != nil &&
		entry.generation == pass.Generation && pass.Generation > uint64(m.passStamp(s, s.daemon.jobs[i].pass, i)) {
		if prev := s.daemon.delivery[i]; prev == nil || prev.generation < pass.Generation {
			f.v.reregistered = true
		}
	}
	m.saveRegistry(s, i, r)
}

// valueAt is the value of a session's target at generation stamp: how many
// times it took a new value up to then.
func (m ldDelivery) valueAt(s *ldState, i int, stamp uint8) uint8 {
	through := (uint32(1) << (uint32(stamp) + 1)) - 1
	masked := uint32(s.daemon.valued[i]) & through
	if masked > 255 {
		return 0
	}
	return uint8(bits.OnesCount32(masked))
}

// passStamp is the pass's generation of a session's target.
func (m ldDelivery) passStamp(s *ldState, pass uint8, i int) uint8 {
	if !s.daemon.passes[pass].ok {
		return 0
	}
	return s.daemon.passes[pass].v.stamps[i]
}

// memberOf is whose list a session with this lifecycle state is in.
func ldMemberOf(life ldLife) ldMember {
	switch life {
	case ldLifeLive:
		return ldMemberThis
	case ldLifeMoved:
		return ldMemberOther
	case ldLifeParked, ldLifeClosed:
		return ldMemberNeither
	}
	panic("unclassified life")
}

// targetChanged: the session's target changed in the published list.
func (m ldDelivery) targetChanged(s *ldState, i int) {
	s.daemon.channel[i]++
	s.daemon.channelMember[i] = ldMemberOf(s.workers[i].life)
	if !m.lagging {
		m.consume(s, i)
	}
}

// consume: the coordinator consumes the newest publication of a session's
// target: the one copy moves on, and the entry of the target that left ends.
func (m ldDelivery) consume(s *ldState, i int) {
	old := s.daemon.stamp[i]
	s.daemon.stamp[i] = s.daemon.channel[i]
	s.daemon.member[i] = s.daemon.channelMember[i]
	// The coordinator concludes the old target's entry only when the
	// session's target changed in place: a session that dropped out of the
	// list (a Move holds it) and came back is not compared with the target it
	// had.
	inPlace := s.daemon.retargeted[i]
	s.daemon.retargeted[i] = false
	if inPlace {
		r := m.registry(s, i)
		r.EndDelivery(m.passTarget(s, i, ldMemberThis, old), nil, "", "")
		m.saveRegistry(s, i, r)
	}
}

// registerPass: the pass registers its deliveries and queues its jobs.
func (m ldDelivery) registerPass(s *ldState, slot int) {
	if !s.daemon.passes[slot].ok {
		return
	}
	pass := s.daemon.passes[slot].v
	pass.registered = true
	s.daemon.passes[slot] = modelSome(pass)
	targets, stamps := pass.targets, pass.stamps
	slotID := uint8(slot)
	for i := 0; i < m.sessions; i++ {
		if !targets[i] {
			continue
		}
		m.beginDelivery(s, i, stamps[i])
		if s.daemon.jobs[i].phase.kind == ldJIdle {
			job := ldIdleJob
			job.phase = ldJPhase{kind: ldJQueued}
			job.pass = slotID
			s.daemon.jobs[i] = job
		} else {
			// The session's earlier delivery finishes first.
			s.daemon.waiting[i] = modelSome(slotID)
		}
	}
	m.endPassIfDone(s)
}

// verdict is the parent's wait on the child whose turn failed, from the
// registry.
func (m ldDelivery) verdict(s *ldState, i int) (LoginFailureVerdict, bool) {
	d := &s.daemon
	if !d.failure[i].ok {
		return nil, false
	}
	failure := d.failure[i].v
	w := &s.workers[i]
	failed := ldTokRef(failure.token)
	var conclusion loginConclusion
	if failure.concl.ok {
		switch concl := failure.concl.v; concl.kind {
		case ldConclRefused:
			conclusion = loginConclusionRefused{identity: LoginFingerprintAccessToken{Value: ldTok(concl.g)}}
		case ldConclDelivered:
			conclusion = loginConclusionDelivered{renewed: concl.renewed}
		case ldConclRenewed:
			conclusion = loginConclusionRenewed{}
		case ldConclUnrefused:
			conclusion = loginConclusionUnrefused{reason: ""}
		}
	}
	var delivery LoginDeliveryState
	if entry := d.delivery[i]; entry != nil && entry.target.ProfileID == "p" {
		delivery = entry.state
	}
	view := d.view[i]
	if view.ok && m.mutant == ldMutantOtherProfileViewIgnored && view.v.moved {
		view = modelOpt[ldView]{}
	}
	var predicted *string
	if m.mutant == ldMutantDaemonPredictsRetry && d.delivery[i] != nil && d.delivery[i].state != ldPending {
		predicted = &failed
	}
	var facts *viewFacts
	if view.ok {
		facts = &viewFacts{
			observedThrough: uint64(view.v.through),
			sameProfile:     !view.v.moved,
		}
		if view.v.held.ok {
			held := ldTokRef(view.v.held.v)
			facts.held = &held
		}
		if m.mutant != ldMutantRetryOwedIgnored {
			facts.retryIntent = predicted
			if facts.retryIntent == nil && view.v.intent.ok {
				intent := ldTokRef(view.v.intent.v)
				facts.retryIntent = &intent
			}
		}
	}
	current := ldIdentity(m.kind, s.canon)
	if m.mutant == ldMutantClaudeOnlyHold && m.kind != HarnessKindClaude {
		// Suppress the current-vs-failed comparison on Codex.
		current = LoginFingerprintAccessToken{Value: failed}
	}
	return holdVerdict(&holdFacts{
		failed:       &failed,
		conclusion:   conclusion,
		delivery:     delivery,
		view:         facts,
		causeOrdinal: uint64(failure.ordinal),
		actorConnected: w.alive &&
			(w.life == ldLifeLive || w.life == ldLifeMoved) &&
			m.mutant != ldMutantNoViewMeansNoPublication,
		current: current,
	}), true
}

type ldVerdictKind uint8

const (
	ldVerdictNone ldVerdictKind = iota
	ldVerdictDeciding
	ldVerdictRetryOwed
	ldVerdictRenewed
	ldVerdictRefused
	ldVerdictUnrefused
)

// verdictKind is the verdict's variant, or ldVerdictNone when the session
// has no failure.
func (m ldDelivery) verdictKind(s *ldState, i int) ldVerdictKind {
	verdict, ok := m.verdict(s, i)
	if !ok {
		return ldVerdictNone
	}
	switch verdict.(type) {
	case LoginFailureVerdictDeciding:
		return ldVerdictDeciding
	case LoginFailureVerdictRetryOwed:
		return ldVerdictRetryOwed
	case LoginFailureVerdictRenewed:
		return ldVerdictRenewed
	case LoginFailureVerdictRefused:
		return ldVerdictRefused
	case LoginFailureVerdictUnrefused:
		return ldVerdictUnrefused
	}
	panic("unclassified verdict")
}

func (m ldDelivery) waitHeld(kind ldVerdictKind) bool {
	return kind == ldVerdictDeciding || kind == ldVerdictRetryOwed
}

// desiredKind is the kind DesiredLogin is asked as: the mutant that stops
// stripping asks as a harness whose copies keep the refresh token.
func (m ldDelivery) desiredKind() HarnessKind {
	if m.mutant == ldMutantDesiredKeepsRefreshToken {
		return HarnessKindKimi
	}
	return m.kind
}

type ldStepInputKind uint8

const (
	ldStepObserved ldStepInputKind = iota
	ldStepInstalled
	ldStepReceived
	ldStepAdopted
)

// ldStepInput is the reply a step is asked about.
type ldStepInput struct {
	kind      ldStepInputKind
	snap      ldSnap  // Installed
	login     ldLogin // Received
	incoming  ldLogin // Adopted
	installed bool    // Adopted
	retained  ldSnap  // Adopted
}

func ldCurBytes(kind HarnessKind, login ldSnap) []byte {
	if !login.ok {
		return nil
	}
	return ldBytes(kind, login.v)
}

// step is what the worker would do for a pass: the login step's view of one
// job.
func (m ldDelivery) step(job *ldJob, input ldStepInput) LoginStep {
	kind := m.kind
	canonical := ldSnapshot(kind, job.cur.login)
	_, desired := DesiredLogin(m.desiredKind(), &canonical, ldCurBytes(kind, job.cur.login))
	session := ldSnapshot(kind, job.sess)
	view := LoginView{
		Kind:      kind,
		Canonical: &canonical,
		Desired:   &desired,
		Session:   &session,
		Unchanged: job.unchanged,
	}
	switch input.kind {
	case ldStepObserved:
		return LoginStepOf(&view, LoginReplyObserved{})
	case ldStepInstalled:
		installed := ldSnapshot(kind, input.snap)
		return LoginStepOf(&view, LoginReplyInstalled{Snapshot: &installed})
	case ldStepReceived:
		incoming := ldSnapshot(kind, modelSome(input.login))
		return LoginStepOf(&view, LoginReplyReceived{
			Incoming:  &incoming,
			Adoptable: CredentialAdoptableAsCanonical(kind, ldBytes(kind, input.login)),
		})
	case ldStepAdopted:
		if m.mutant == ldMutantPulledAfterAdoption {
			// Apply the adoption rule for a harness that keeps its refresh token.
			view.Kind = HarnessKindKimi
		}
		incoming := ldSnapshot(kind, modelSome(input.incoming))
		retained := ldSnapshot(kind, input.retained)
		return LoginStepOf(&view, LoginReplyAdopted{
			Incoming:  &incoming,
			Installed: input.installed,
			Retained:  &retained,
		})
	}
	panic("unclassified step input")
}

// ldStepIs reports whether step is Done(PushMismatch).
func ldStepIsPushMismatch(step LoginStep) bool {
	done, ok := step.(LoginStepDone)
	if !ok {
		return false
	}
	_, mismatch := done.End.(LoginEndPushMismatch)
	return mismatch
}

// advance carries out what a step asks that needs no request, until it asks
// for one or ends.
func (m ldDelivery) advance(s *ldState, i int, step LoginStep) {
	for {
		switch current := step.(type) {
		case LoginStepPush:
			s.daemon.jobs[i].phase = ldJPhase{kind: ldJReady, next: ldNextPush}
			return
		case LoginStepPull:
			s.daemon.jobs[i].phase = ldJPhase{kind: ldJReady, next: ldNextPull}
			return
		case LoginStepAdopt:
			panic("an adoption follows a received copy")
		case LoginStepReread:
			// `ProfileLogin::for_target`: the newest published reading.
			if !s.daemon.published.ok {
				m.finish(s, i, ldFinish{failed: true})
				return
			}
			job := &s.daemon.jobs[i]
			job.cur = s.daemon.published.v
			// Decided against the snapshot LoginStepOf returned.
			if m.mutant != ldMutantStaleRereadSession {
				session := current.Session
				job.sess = ldLoginOf(m.kind, &session)
			}
			job.rereads = min(job.rereads+1, 4)
			if job.rereads >= 4 {
				s.ev.jobLooped = true
			}
			job.unchanged = false
			job.pulled = job.pulled || current.Pulled
			copied := *job
			step = m.step(&copied, ldStepInput{kind: ldStepObserved})
		case LoginStepDone:
			m.finish(s, i, ldFinish{end: current.End})
			return
		default:
			panic("unclassified login step")
		}
	}
}

func (m ldDelivery) finish(s *ldState, i int, how ldFinish) {
	job := s.daemon.jobs[i]
	m.releaseJob(s, i)
	failed := how.failed
	pushed := false
	var unchanged modelOpt[ldSnap]
	if !how.failed {
		switch end := how.end.(type) {
		case LoginEndPushMismatch, LoginEndNoProgress:
			failed = true
		case LoginEndPushed:
			pushed = true
		case LoginEndInSync:
			if end.Unchanged {
				unchanged = modelSome(job.cur.login)
			}
		case LoginEndCopyIgnored, LoginEndPulled:
		}
	}
	awaitsWorker := !failed && (unchanged.ok || pushed)
	if awaitsWorker {
		if m.mutant == ldMutantConcludeOnPush && pushed {
			r := m.registry(s, i)
			if entry := r.deliveries[ldSid(i)]; entry != nil {
				entry.state = ldConfirmedState
			}
			m.saveRegistry(s, i, r)
		}
	} else if !(failed && m.mutant == ldMutantFailedDeliveryStaysPending) {
		passStamp := m.passStamp(s, job.pass, i)
		m.endDelivery(s, i, job.reqFp, passStamp)
	}
	if failed {
		s.daemon.reported[i] = ldReportFailed
	} else {
		s.daemon.reported[i] = ldReportDone
	}
	if slot := &s.daemon.passes[job.pass]; slot.ok &&
		slot.v.trigger == (ldTrigger{kind: ldTriggerCause, i: uint8(i)}) {
		pass := slot.v
		var basis modelOpt[ldReading]
		if job.evidence.ok {
			basis = pass.pinned
		}
		token := job.evidence
		if job.pulled {
			token = modelOpt[uint8]{}
		}
		pass.outcome = modelSome(ldOutcome{
			token:      token,
			basis:      basis,
			unchanged:  unchanged,
			pushed:     pushed,
			pulled:     job.pulled,
			failed:     failed,
			superseded: job.superseded,
		})
		slot.v = pass
	}
	m.endPassIfDone(s)
}

// releaseJob: the session's job is over: the delivery waiting behind it, if
// any, is next.
func (m ldDelivery) releaseJob(s *ldState, i int) {
	s.daemon.jobs[i] = ldIdleJob
	if waiting := s.daemon.waiting[i]; waiting.ok {
		s.daemon.waiting[i] = modelOpt[uint8]{}
		job := ldIdleJob
		job.phase = ldJPhase{kind: ldJQueued}
		job.pass = waiting.v
		s.daemon.jobs[i] = job
	}
}

func (m ldDelivery) endPassIfDone(s *ldState) {
	for slot := range s.daemon.passes {
		slotID := uint8(slot)
		busy := false
		for _, job := range s.daemon.jobs {
			if job.phase.kind != ldJIdle && job.pass == slotID {
				busy = true
			}
		}
		for _, waiting := range s.daemon.waiting {
			if waiting == modelSome(slotID) {
				busy = true
			}
		}
		pass := s.daemon.passes[slot]
		unregistered := pass.ok && !pass.v.registered
		if !pass.ok || busy || unregistered {
			continue
		}
		s.daemon.passes[slot] = modelOpt[ldPass]{}
		if pass.v.trigger.kind == ldTriggerCause {
			s.daemon.toConclude[pass.v.trigger.i] = pass
		}
	}
	// What a reading was taken for matters only while a pass runs.
	if !s.daemon.passes[0].ok && !s.daemon.passes[1].ok && s.daemon.published.ok {
		published := s.daemon.published.v
		published.locked = false
		published.cause = modelOpt[ldPair]{}
		s.daemon.published = modelSome(published)
	}
}

// conclude is `RejectedLogins::conclude`, for the failure a pass reconciled.
func (m ldDelivery) conclude(s *ldState, i int, pass ldPass) {
	if !s.daemon.failure[i].ok {
		return
	}
	failure := s.daemon.failure[i].v
	if failure.ordinal != pass.causeOrdinal {
		return
	}
	if m.mutant == ldMutantSharedEvidenceSlot && pass.outcome.ok {
		// Judged against whatever reading was taken last.
		outcome := pass.outcome.v
		slot := s.daemon.lockedSlot
		outcome.token = modelOpt[uint8]{}
		if slot.ok && slot.v.login.ok {
			outcome.token = modelSome(slot.v.login.v.g)
		}
		outcome.basis = slot
		pass.outcome = modelSome(outcome)
	}
	token := ldTok(failure.token)
	cause := CredentialSyncCause{
		SessionID:        ldSid(i),
		Ordinal:          uint64(failure.ordinal),
		Reason:           CredentialSyncReasonAuthenticationFailure,
		LoginFingerprint: &token,
	}
	var outcomes []CredentialSyncOutcome
	if pass.outcome.ok {
		outcome := pass.outcome.v
		var actions []CredentialSyncAction
		if outcome.pushed {
			actions = append(actions, CredentialSyncActionPushed)
		}
		if outcome.pulled {
			actions = append(actions, CredentialSyncActionPulled)
		}
		entry := CredentialSyncOutcome{SessionID: ldSid(i)}
		if outcome.token.ok {
			current := ldTok(outcome.token.v)
			entry.CurrentAccessToken = &current
		}
		if outcome.unchanged.ok {
			entry.UnchangedLogin = ldIdentity(m.kind, outcome.unchanged.v)
		}
		if outcome.failed {
			failureText := "the login step failed"
			entry.Failure = &failureText
		} else {
			entry.Actions = actions
		}
		outcomes = []CredentialSyncOutcome{entry}
	}
	result := CredentialSyncResult{
		ProfileID: "p",
		Trigger:   &cause,
		Outcomes:  outcomes,
	}
	profile := NewHarnessProfile(m.kind, "/profile")
	conclusion := (&RejectedLogins{}).syncConclusion(&result, &cause, &profile)
	if m.mutant == ldMutantRefuseUntriedToken && len(outcomes) > 0 && outcomes[0].UnchangedLogin != nil {
		conclusion = loginConclusionRefused{identity: outcomes[0].UnchangedLogin}
	}
	var concl ldConcl
	switch conclusion := conclusion.(type) {
	case loginConclusionRefused:
		access, isAccess := conclusion.identity.(LoginFingerprintAccessToken)
		switch {
		case !isAccess:
			concl = ldConcl{kind: ldConclUnrefused}
		case m.mutant == ldMutantNoRefusalConcluded:
			concl = ldConcl{kind: ldConclUnrefused}
		default:
			g := ldGenOf(access.Value)
			// The refusal rests on a reading taken under the native lock,
			// after this failure, that RefusalVerdict reads as the token that
			// failed.
			evidenced := false
			if pass.outcome.ok && pass.outcome.v.basis.ok {
				basis := pass.outcome.v.basis.v
				var loginToken *string
				if basis.login.ok {
					text := ldTok(basis.login.v.g)
					loginToken = &text
				}
				failed := ldTok(failure.token)
				evidenced = RefusalVerdict(&RefusalEvidence{
					Failed:         &failed,
					LoginToken:     loginToken,
					LoginUnderLock: basis.locked,
					Pinned:         &PinnedReading{UnderLock: basis.locked, SameBytes: true},
				}) == AuthenticationVerdictCurrentLoginRefused &&
					basis.cause == modelSome(ldPair{uint8(i), failure.ordinal})
			}
			if m.kind == HarnessKindClaude && !evidenced {
				s.ev.refusedWithoutEvidence = true
			}
			if pass.outcome.ok && pass.outcome.v.superseded {
				s.ev.refusedAReplacedLogin = true
			}
			if m.kind == HarnessKindCodex && g != failure.token {
				s.ev.refusedUntriedToken = true
			}
			s.daemon.refusal = modelSome(g)
			concl = ldConcl{kind: ldConclRefused, g: g}
		}
	case loginConclusionDelivered:
		concl = ldConcl{kind: ldConclDelivered, renewed: conclusion.renewed}
	case loginConclusionRenewed:
		concl = ldConcl{kind: ldConclRenewed}
	case loginConclusionUnrefused:
		concl = ldConcl{kind: ldConclUnrefused}
	default:
		panic("unclassified conclusion")
	}
	failure.concl = modelSome(concl)
	s.daemon.failure[i] = modelSome(failure)
}

// serve: the worker acts on a request in one transition and returns its
// outcome. False when the worker is not there.
func (m ldDelivery) serve(s *ldState, i int, next ldNext, job *ldJob, refuse bool) (ldFlight, bool) {
	if !s.workers[i].alive {
		return ldFlight{}, false
	}
	if s.workers[i].op != ldOpNone || s.workers[i].life != ldLifeLive {
		s.ev.sentWhileUnavailable = true
	}
	if refuse {
		return ldFlight{next: next, refused: true}, true
	}
	kind := m.kind
	held := s.workers[i].held
	switch next {
	case ldNextState:
		return ldFlight{next: next, snap: held}, true
	case ldNextPull:
		return ldFlight{next: next, refused: !held.ok, snap: held}, true
	case ldNextPush:
		// What is sent is what DesiredLogin returns; the worker keeps the
		// login those bytes are of.
		canonical := ldSnapshot(kind, job.cur.login)
		incomingBytes, incomingSnap := DesiredLogin(m.desiredKind(), &canonical, ldCurBytes(kind, job.cur.login))
		if canonical.Present {
			incomingSnap = CredentialSnapshotOf(kind, incomingBytes)
		}
		incoming := ldLoginOf(kind, &incomingSnap)
		// Rejection is about the target value and the worker's read-back,
		// even if the target has since returned at another generation.
		value := m.valueAt(s, i, m.passStamp(s, job.pass, i))
		if rejected := s.ev.rejected; rejected.ok &&
			rejected.v.fp == job.reqFp && rejected.v.readBack == held && rejected.v.value == value {
			s.ev.repeatedRejectedInstall = true
		}
		currentSnapshot := ldSnapshot(kind, held)
		currentBytes := ldCurBytes(kind, held)
		replace := incoming.ok &&
			(m.mutant == ldMutantWorkerInstallsUnconditionally ||
				InstallOutcomeOf(InstallPolicySessionCopy, kind, &currentSnapshot, currentBytes, &incomingSnap, incomingBytes) ==
					InstallOutcomeReplace)
		if replace {
			if held.ok && incoming.ok && incoming.v.g < held.v.g {
				s.ev.regressed = true
			}
			s.workers[i].held = incoming
			if s.workers[i].alterNext {
				// The install did not take: it reads back as the previous
				// generation.
				s.workers[i].alterNext = false
				if incoming.ok {
					login := incoming.v
					login.g = max(login.g-boolToU8(login.g > 0), 1)
					s.workers[i].held = modelSome(login)
				} else {
					s.workers[i].held = ldSnap{}
				}
			}
			if s.workers[i].failed.ok && m.mutant == ldMutantRetryOnlyOnInstall {
				s.workers[i].installedSF = true
			}
		}
		return ldFlight{next: next, snap: s.workers[i].held}, true
	}
	panic("unclassified request")
}

func boolToU8(value bool) uint8 {
	if value {
		return 1
	}
	return 0
}

// complete: the daemon hears a reply, or hears that there is none.
func (m ldDelivery) complete(s *ldState, i int, flight ldFlight, delivered bool) {
	if !delivered || flight.refused {
		m.finish(s, i, ldFinish{failed: true})
		return
	}
	kind := m.kind
	job := s.daemon.jobs[i]
	switch flight.next {
	case ldNextState:
		// The worker's copy is the one a rejected install read back as: the
		// same login is not sent again.
		if s.daemon.rejection[i] != nil {
			pass := m.passTarget(s, i, ldMemberThis, m.passStamp(s, job.pass, i))
			held := ldSnapshot(kind, flight.snap)
			if m.registry(s, i).DeliveryMismatch(pass.Target, job.reqFp, &held) {
				m.finish(s, i, ldFinish{failed: true})
				return
			}
		}
		s.daemon.jobs[i].sess = flight.snap
		copied := s.daemon.jobs[i]
		step := m.step(&copied, ldStepInput{kind: ldStepObserved})
		m.advance(s, i, step)
	case ldNextPush:
		step := m.step(&job, ldStepInput{kind: ldStepInstalled, snap: flight.snap})
		if ldStepIsPushMismatch(step) && job.reqFp != "" {
			stamp := m.passStamp(s, job.pass, i)
			s.ev.rejected = modelSome(ldRejected{fp: job.reqFp, readBack: flight.snap, value: m.valueAt(s, i, stamp)})
			if s.daemon.published.ok && ldFp(kind, s.daemon.published.v.login) == job.reqFp {
				r := m.registry(s, i)
				pass := m.passTarget(s, i, ldMemberThis, stamp)
				readBack := ldSnapshot(kind, flight.snap)
				evidence := &readBack
				if m.mutant == ldMutantEvidenceNeedsGeneration && !r.mayChange(DeliveryChangeConclude, pass) {
					evidence = nil
				}
				if m.mutant == ldMutantNewerEntryDropsEvidence && flight.reregistered {
					evidence = nil
				}
				r.ConcludeDelivery(pass, job.reqFp, job.reqFp, ldConcluded, evidence)
				if flight.reregistered && r.DeliveryMismatch(pass.Target, job.reqFp, &readBack) {
					s.ev.lateReplyRejectionRemembered = true
				}
				m.saveRegistry(s, i, r)
			}
		}
		m.advance(s, i, step)
	case ldNextPull:
		if !flight.snap.ok {
			panic("a refused read has no copy")
		}
		received := flight.snap.v
		step := m.step(&job, ldStepInput{kind: ldStepReceived, login: received})
		if _, adopt := step.(LoginStepAdopt); !adopt {
			m.advance(s, i, step)
			return
		}
		// The profile's owner adopts under its decision lock and the native
		// login lock, rereading the destination.
		canon := ldSnapshot(kind, s.canon)
		canonBytes := ldCurBytes(kind, s.canon)
		incoming := ldSnapshot(kind, modelSome(received))
		incomingBytes := ldBytes(kind, received)
		installed := InstallOutcomeOf(InstallPolicyCanonical, kind, &canon, canonBytes, &incoming, incomingBytes) ==
			InstallOutcomeReplace
		var publishedBefore modelOpt[CredentialSnapshot]
		if s.daemon.published.ok {
			publishedBefore = modelSome(ldSnapshot(kind, s.daemon.published.v.login))
		}
		if installed {
			s.canon = modelSome(received)
		}
		retained := s.canon
		if installed {
			retained = modelSome(received)
		}
		if installed || !publishedBefore.ok || !publishedBefore.v.Equal(ldSnapshot(kind, retained)) {
			s.daemon.published = modelSome(ldReading{login: s.canon})
			s.daemon.pulled = true
		}
		job = s.daemon.jobs[i]
		step = m.step(&job, ldStepInput{
			kind:      ldStepAdopted,
			incoming:  received,
			installed: installed,
			retained:  retained,
		})
		if installed {
			s.daemon.jobs[i].pulled = true
		}
		m.advance(s, i, step)
		// A later pass can repair the copy. This job must request the push.
		if installed && kind.CopiesOmitRefreshToken() &&
			s.daemon.jobs[i].phase != (ldJPhase{kind: ldJReady, next: ldNextPush}) {
			s.ev.skippedStripPush = true
		}
	}
}

func ldDropView(s *ldState, i int) { s.daemon.view[i] = modelOpt[ldView]{} }

func (m ldDelivery) release(s *ldState, i int) {
	if s.daemon.owed[i] && m.mutant != ldMutantNoWakeOnRelease {
		s.daemon.owed[i] = false
		s.daemon.wake[i] = true
	}
}

func (m ldDelivery) InitStates() []ldState {
	if !(m.budget.crash > 0 && m.budget.workerCrash > 0 && m.budget.lost > 0) {
		panic("a scenario may not disable a fault: daemon crash, worker crash or lost reply")
	}
	workers := [ldS]ldWorker{ldWorkerAt(ldSnap{}), ldWorkerAt(ldSnap{})}
	for index := range workers {
		worker := &workers[index]
		if index < m.sessions {
			worker.held = m.held[index]
			if index == 0 && m.failedAtStart {
				worker.ordinal = 2
				worker.lastPrompt = 1
				worker.failed = modelSome(ldFailed{token: 1, accepted: 1, terminal: 2})
				if m.cancelledAtStart {
					worker.ordinal = 3
					worker.withdrawn = modelSome(uint8(3))
				}
			}
		} else {
			worker.life = ldLifeClosed
			worker.alive = false
		}
	}
	var view [ldS]modelOpt[ldView]
	for index := range workers {
		// The daemon is up and its workers are connected and have published.
		if index < m.sessions {
			view[index] = modelSome(m.publication(&workers[index]))
		}
	}
	daemon := ldDaemon{
		ticks:         m.ticks,
		view:          view,
		member:        [ldS]ldMember{ldMemberThis, ldMemberThis},
		channelMember: [ldS]ldMember{ldMemberThis, ldMemberThis},
	}
	for i := range daemon.jobs {
		daemon.jobs[i] = ldIdleJob
	}
	return []ldState{{
		canon:     m.canon,
		validFrom: m.validFrom,
		renewing:  m.renewing,
		daemon:    daemon,
		workers:   workers,
		budget:    m.budget,
	}}
}

func (m ldDelivery) Actions(s ldState) []ldAction {
	var out []ldAction
	d := &s.daemon
	b := &s.budget
	// The coordinator starts a pass.
	idle := !d.passes[0].ok && !d.passes[1].ok
	running := 0
	for _, pass := range d.passes {
		if pass.ok {
			running++
		}
	}
	if running < m.maxPasses {
		if d.ticks > 0 && m.needsAttention(&s) && idle {
			out = append(out, ldAction{kind: ldActStart, trigger: ldTrigger{kind: ldTriggerTick}})
		}
		for i := 0; i < m.sessions; i++ {
			index := uint8(i)
			if d.pendingCause[i] {
				// The locked read waits for a renewal; if it cannot take the
				// lock in time, it reads plainly.
				out = append(out, ldAction{kind: ldActStart, trigger: ldTrigger{kind: ldTriggerCause, i: index}, flag: !s.renewing})
			}
			// A returning session can register while its previous job
			// still owns the connection. The jobs themselves serialize.
			if d.wake[i] {
				out = append(out, ldAction{kind: ldActStart, trigger: ldTrigger{kind: ldTriggerWake, i: index}})
			}
		}
		if d.pulled && idle {
			out = append(out, ldAction{kind: ldActStart, trigger: ldTrigger{kind: ldTriggerPulled}})
		}
		if d.syncNow {
			out = append(out, ldAction{kind: ldActStart, trigger: ldTrigger{kind: ldTriggerRenewed}})
		}
	}
	for slot, pass := range d.passes {
		if pass.ok && !pass.v.registered {
			out = append(out, ldAction{kind: ldActRegister, i: slot})
		}
	}
	for i := 0; i < m.sessions; i++ {
		w := &s.workers[i]
		// The other profile's pass runs once its publication is consumed; the
		// mutant never queues it.
		if d.member[i] == ldMemberOther &&
			m.mutant != ldMutantSkipWithoutSettling &&
			(d.delivery[i] == nil || d.delivery[i].target.ProfileID != "q") {
			out = append(out, ldAction{kind: ldActOtherPass, i: i})
		}
		// Jobs and their requests.
		switch d.jobs[i].phase.kind {
		case ldJQueued:
			out = append(out, ldAction{kind: ldActJobStart, i: i})
		case ldJReady:
			out = append(out, ldAction{kind: ldActSend, i: i})
			if b.refuse > 0 && m.faultOn(i) {
				out = append(out, ldAction{kind: ldActSend, i: i, flag: true})
			}
		case ldJWaiting, ldJIdle:
		}
		if flight := s.flights[i]; flight.ok {
			// Adoption waits for a renewal that holds the native lock.
			if !(flight.v.next == ldNextPull && s.renewing) {
				out = append(out, ldAction{kind: ldActDeliver, i: i})
			}
			if b.lost > 0 && m.faultOn(i) {
				out = append(out, ldAction{kind: ldActLose, i: i})
			}
		}
		// What the daemon learns of the worker.
		if m.publishes(w) && d.view[i] != modelSome(m.recorded(d.view[i], m.publication(w))) {
			out = append(out, ldAction{kind: ldActPublish, i: i})
		}
		if d.toConclude[i].ok {
			out = append(out, ldAction{kind: ldActConclude, i: i})
		}
		if w.failed.ok && w.alive && w.life == ldLifeLive &&
			(!d.failure[i].ok || d.failure[i].v.ordinal != w.failed.v.terminal) {
			out = append(out, ldAction{kind: ldActAccept, i: i})
		}
		// What the worker does on its own.
		if w.alive && w.life == ldLifeLive {
			if b.turns > 0 && !w.turn.running {
				out = append(out, ldAction{kind: ldActTurnStart, i: i})
			}
			if b.withdraw > 0 && w.failed.ok {
				out = append(out, ldAction{kind: ldActWithdraw, i: i})
			}
			if b.configure > 0 && w.lastPrompt == 0 && !w.turn.running {
				out = append(out, ldAction{kind: ldActConfigure, i: i})
			}
			if b.hold > 0 && !w.hold {
				out = append(out, ldAction{kind: ldActHoldOn, i: i})
			}
			if b.refresh > 0 && m.faultOn(i) && w.held.ok && w.held.v.refresh {
				out = append(out, ldAction{kind: ldActWorkerRefresh, i: i})
			}
		}
		if b.retarget > 0 && m.faultOn(i) && w.alive && w.life == ldLifeLive {
			out = append(out, ldAction{kind: ldActRetarget, i: i})
		}
		if b.flicker > 0 && m.faultOn(i) && w.life == ldLifeLive && d.channelMember[i] == ldMemberThis {
			out = append(out, ldAction{kind: ldActListLeave, i: i})
		}
		if w.life == ldLifeLive && d.channelMember[i] == ldMemberNeither {
			out = append(out, ldAction{kind: ldActListReturn, i: i})
		}
		if d.channel[i] != d.stamp[i] {
			out = append(out, ldAction{kind: ldActConsume, i: i})
		}
		if b.alter > 0 && m.faultOn(i) && w.alive && w.life == ldLifeLive && !w.alterNext {
			out = append(out, ldAction{kind: ldActAlterInstall, i: i})
		}
		if w.hold {
			out = append(out, ldAction{kind: ldActHoldOff, i: i})
		}
		if w.turn.running {
			out = append(out, ldAction{kind: ldActTurnEnd, i: i})
		}
		if m.retryEnabled(w) {
			out = append(out, ldAction{kind: ldActRetry, i: i})
		}
		// Lifecycle and leases.
		free := !ldHoldsConnection(&d.jobs[i]) || m.mutant == ldMutantLifecycleSkipsConnectionWait
		quiet := !ldHoldsConnection(&d.jobs[i])
		if w.alive && w.life == ldLifeLive && w.op == ldOpNone && !w.leased {
			if b.leases > 0 && quiet && m.faultOn(i) {
				out = append(out, ldAction{kind: ldActLeaseBegin, i: i})
			}
			if b.ops > 0 && free && m.faultOn(i) {
				out = append(out, ldAction{kind: ldActOpBegin, i: i, op: ldOpFence})
				out = append(out, ldAction{kind: ldActOpBegin, i: i, op: ldOpClose})
			}
			if b.parks > 0 && quiet && !w.turn.running && m.faultOn(i) {
				out = append(out, ldAction{kind: ldActPark, i: i})
			}
		}
		if w.leased {
			out = append(out, ldAction{kind: ldActLeaseEnd, i: i})
		}
		if w.op != ldOpNone {
			out = append(out, ldAction{kind: ldActOpEnd, i: i})
			if w.op == ldOpFence && b.moves > 0 {
				out = append(out, ldAction{kind: ldActOpEnd, i: i, flag: true})
			}
		}
		if w.life == ldLifeParked {
			out = append(out, ldAction{kind: ldActWake, i: i})
		}
		// Crashes and recoveries.
		if w.alive && b.workerCrash > 0 && m.faultOn(i) {
			out = append(out, ldAction{kind: ldActWorkerCrash, i: i})
		}
		if !w.alive && (w.life == ldLifeLive || w.life == ldLifeMoved) {
			out = append(out, ldAction{kind: ldActWorkerRecover, i: i})
		}
	}
	if b.unreadable > 0 && !s.unreadable {
		out = append(out, ldAction{kind: ldActLoginUnreadable})
	}
	if s.unreadable {
		out = append(out, ldAction{kind: ldActLoginReadable})
	}
	if !s.renewing && s.canon.ok {
		if b.renew > 0 {
			out = append(out, ldAction{kind: ldActRenewBegin})
		}
		if b.revoke > 0 {
			out = append(out, ldAction{kind: ldActRevoke})
		}
	}
	if s.renewing {
		out = append(out, ldAction{kind: ldActRenewEnd})
	}
	if b.crash > 0 {
		out = append(out, ldAction{kind: ldActDaemonCrash})
	}
	return out
}

func (m ldDelivery) NextState(last ldState, action ldAction) (ldState, bool) {
	s := last
	kind := m.kind
	i := action.i
	switch action.kind {
	case ldActStart:
		trigger := action.trigger
		switch trigger.kind {
		case ldTriggerTick:
			s.daemon.ticks--
		case ldTriggerCause:
			s.daemon.pendingCause[trigger.i] = false
		case ldTriggerWake:
			s.daemon.wake[trigger.i] = false
		case ldTriggerPulled:
			s.daemon.pulled = false
		case ldTriggerRenewed:
			s.daemon.syncNow = false
		}
		var cause modelOpt[ldPair]
		if trigger.kind == ldTriggerCause {
			if failure := s.daemon.failure[trigger.i]; failure.ok {
				cause = modelSome(ldPair{trigger.i, failure.v.ordinal})
			}
		}
		reading := ldReading{locked: action.flag && m.kind == HarnessKindClaude, cause: cause, error: s.unreadable}
		if !s.unreadable {
			reading.login = s.canon
		}
		if m.mutant != ldMutantPassReusesStaleReading || !s.daemon.published.ok {
			s.daemon.published = modelSome(reading)
		}
		if m.mutant == ldMutantSharedEvidenceSlot {
			s.daemon.lockedSlot = modelSome(reading)
		}
		slot := -1
		for index, pass := range s.daemon.passes {
			if !pass.ok {
				slot = index
				break
			}
		}
		if slot < 0 {
			panic("a free pass slot")
		}
		var targets [ldS]bool
		for index := 0; index < m.sessions; index++ {
			wanted := true
			if trigger.kind == ldTriggerWake {
				wanted = int(trigger.i) == index
			}
			targets[index] = wanted && s.daemon.member[index] == ldMemberThis
		}
		// The pass takes its targets, and their generations, from the
		// publication the registry holds; the mutant reads the channel, which
		// can be ahead of it.
		stamps := s.daemon.stamp
		if m.mutant == ldMutantPassReadsNewerPublication {
			stamps = s.daemon.channel
		}
		pass := ldPass{
			trigger: trigger,
			targets: targets,
			stamps:  stamps,
		}
		if cause.ok {
			pass.pinned = modelSome(reading)
			pass.causeOrdinal = cause.v.b
		}
		s.daemon.passes[slot] = modelSome(pass)
		if !m.splitStart {
			m.registerPass(&s, slot)
		}
	case ldActOtherPass:
		r := m.registry(&s, i)
		pass := m.passTarget(&s, i, ldMemberOther, s.daemon.stamp[i])
		if m.qRegisters {
			r.StartDelivery(pass, "other", "other")
		} else {
			r.SettleDelivery(pass, "")
		}
		m.saveRegistry(&s, i, r)
	case ldActRegister:
		if pass := s.daemon.passes[i]; !pass.ok || pass.v.registered {
			return last, false
		}
		m.registerPass(&s, i)
	case ldActJobStart:
		w := s.workers[i]
		if m.busy(&w) {
			// The actor refuses the job and wakes the session when it can
			// take one.
			m.releaseJob(&s, i)
			s.daemon.reported[i] = ldReportDeferred
			s.daemon.owed[i] = true
			m.endPassIfDone(&s)
			return s, true
		}
		facts := TargetFactsCurrent()
		switch w.life {
		case ldLifeLive:
			facts.Record = RecordFactsPresent
		case ldLifeParked:
			facts.Record = RecordFactsNotPollable
		case ldLifeMoved:
			facts.Record = RecordFactsOtherProfile
		case ldLifeClosed:
			facts.Record = RecordFactsAbsent
		}
		facts.Closing = w.op == ldOpClose
		facts.MoveFenced = w.op == ldOpFence
		if m.mutant == ldMutantAdmissionIgnoresLifecycle {
			facts.Closing = false
			facts.MoveFenced = false
		}
		if !TargetAdmissionOf(&facts).IsAdmitted() {
			m.releaseJob(&s, i)
			s.daemon.reported[i] = ldReportDeferred
			m.endPassIfDone(&s)
			return s, true
		}
		if !s.daemon.published.ok || s.daemon.published.v.error {
			s.daemon.jobs[i].phase = ldJPhase{kind: ldJReady, next: ldNextState}
			m.finish(&s, i, ldFinish{failed: true})
			return s, true
		}
		published := s.daemon.published.v
		jobPass := s.daemon.jobs[i].pass
		var pinned modelOpt[ldReading]
		if slot := s.daemon.passes[jobPass]; slot.ok &&
			slot.v.trigger == (ldTrigger{kind: ldTriggerCause, i: uint8(i)}) {
			pinned = slot.v.pinned
		}
		// The failed session is delivered the newest login; only its evidence
		// comes from the pass's own reading. (3df2924ed: the mutant delivers
		// and judges the pinned one.)
		cur := published
		if m.mutant == ldMutantPinnedLoginDelivered && pinned.ok {
			cur = pinned.v
		}
		var evidence modelOpt[uint8]
		if pinned.ok {
			judged := cur
			var loginToken *string
			if judged.login.ok {
				text := ldTok(judged.login.v.g)
				loginToken = &text
			}
			unlocked := m.mutant == ldMutantUnlockedEvidenceAccepted
			token := LockedEvidence(&RefusalEvidence{
				LoginToken:     loginToken,
				LoginUnderLock: judged.locked || unlocked,
				Pinned: &PinnedReading{
					UnderLock: pinned.v.locked || unlocked,
					SameBytes: pinned.v.login == judged.login,
				},
			})
			switch {
			case m.mutant == ldMutantFailedTokenJudgedCurrent:
				if failure := s.daemon.failure[i]; failure.ok {
					evidence = modelSome(failure.v.token)
				}
			case token != nil:
				evidence = modelSome(ldGenOf(*token))
			}
		}
		var publishedG, pinnedG uint8
		if published.login.ok {
			publishedG = published.login.v.g
		}
		if pinned.ok && pinned.v.login.ok {
			pinnedG = pinned.v.login.v.g
		}
		s.daemon.jobs[i] = ldJob{
			phase:      ldJPhase{kind: ldJReady, next: ldNextState},
			pass:       jobPass,
			cur:        cur,
			unchanged:  true,
			reqFp:      ldFp(kind, cur.login),
			evidence:   evidence,
			superseded: pinned.ok && publishedG > pinnedG,
		}
	case ldActSend:
		job := s.daemon.jobs[i]
		if job.phase.kind != ldJReady {
			return last, false
		}
		next := job.phase.next
		refuse := action.flag
		if refuse {
			s.budget.refuse--
		}
		if flight, ok := m.serve(&s, i, next, &job, refuse); ok {
			s.flights[i] = modelSome(flight)
			s.daemon.jobs[i].phase = ldJPhase{kind: ldJWaiting}
		} else {
			// The connection is gone: the request fails at once.
			m.finish(&s, i, ldFinish{failed: true})
		}
	case ldActDeliver:
		flight := s.flights[i]
		if !flight.ok {
			return last, false
		}
		s.flights[i] = modelOpt[ldFlight]{}
		m.complete(&s, i, flight.v, true)
	case ldActLose:
		flight := s.flights[i]
		if !flight.ok {
			return last, false
		}
		s.flights[i] = modelOpt[ldFlight]{}
		s.budget.lost--
		s.ev.lost |= ldLostBit(flight.v.next, flight.v.refused)
		m.complete(&s, i, flight.v, false)
	case ldActPublish:
		view := m.recorded(s.daemon.view[i], m.publication(&s.workers[i]))
		r := m.registry(&s, i)
		m.observe(r, i, view)
		s.daemon.view[i] = modelSome(view)
		m.saveRegistry(&s, i, r)
	case ldActConclude:
		pass := s.daemon.toConclude[i]
		if !pass.ok {
			return last, false
		}
		s.daemon.toConclude[i] = modelOpt[ldPass]{}
		m.conclude(&s, i, pass.v)
	case ldActAccept:
		if !s.workers[i].failed.ok {
			return last, false
		}
		failed := s.workers[i].failed.v
		// A newer failure replaces the older registered one.
		s.daemon.failure[i] = modelSome(ldFailure{token: failed.token, ordinal: failed.terminal})
		s.daemon.pendingCause[i] = true
	case ldActTurnStart:
		s.budget.turns--
		w := &s.workers[i]
		w.ordinal++
		w.lastPrompt = w.ordinal
		w.restarted = false
		var token uint8
		if w.held.ok {
			token = w.held.v.g
		}
		w.turn = ldTurn{running: true, token: token}
	case ldActTurnEnd:
		validFrom := s.validFrom
		w := &s.workers[i]
		if !w.turn.running {
			return last, false
		}
		token := w.turn.token
		w.turn = ldTurn{}
		if token > 0 && token >= validFrom {
			w.failed = modelOpt[ldFailed]{}
		} else {
			w.ordinal++
			w.failed = modelSome(ldFailed{token: token, accepted: w.lastPrompt, terminal: w.ordinal})
			w.retried = 0
			w.installedSF = false
			// A connected daemon hears the completion with the view that
			// carries its ordinal. One that is not (it crashed since) learns
			// of it when it reconnects: Accept.
			if s.daemon.view[i].ok {
				failed := w.failed.v
				s.daemon.view[i] = modelSome(m.recorded(s.daemon.view[i], m.publication(w)))
				s.daemon.failure[i] = modelSome(ldFailure{token: failed.token, ordinal: failed.terminal})
				s.daemon.pendingCause[i] = true
			}
		}
	case ldActRetry:
		w := &s.workers[i]
		if w.hold || w.turn.running {
			s.ev.retriedIntoBusy = true
		}
		w.retried = 1
		w.ordinal++
		w.lastPrompt = w.ordinal
		var token uint8
		if w.held.ok {
			token = w.held.v.g
		}
		w.turn = ldTurn{running: true, token: token}
	case ldActWithdraw, ldActConfigure:
		if action.kind == ldActWithdraw {
			s.budget.withdraw--
		} else {
			s.budget.configure--
		}
		w := &s.workers[i]
		w.ordinal++
		w.withdrawn = modelSome(w.ordinal)
	case ldActHoldOn:
		s.budget.hold--
		s.workers[i].hold = true
	case ldActHoldOff:
		s.workers[i].hold = false
	case ldActWorkerRefresh:
		s.budget.refresh--
		if !s.workers[i].held.ok {
			return last, false
		}
		held := s.workers[i].held.v
		var canonG uint8
		if s.canon.ok {
			canonG = s.canon.v.g
		}
		g := max(held.g, canonG) + 1
		s.workers[i].held = modelSome(ldFull(g))
		s.validFrom = g
		s.daemon.ticks = m.ticks
	case ldActRetarget:
		s.budget.retarget--
		s.daemon.retargeted[i] = true
		m.targetChanged(&s, i)
		s.daemon.valued[i] |= 1 << s.daemon.channel[i]
	case ldActListLeave:
		s.budget.flicker--
		s.daemon.channel[i]++
		s.daemon.channelMember[i] = ldMemberNeither
		if !m.lagging {
			m.consume(&s, i)
		}
	case ldActListReturn:
		// The session is wanted again, with the target it had.
		s.daemon.wake[i] = true
		m.targetChanged(&s, i)
	case ldActConsume:
		m.consume(&s, i)
	case ldActAlterInstall:
		s.budget.alter--
		s.workers[i].alterNext = true
	case ldActLoginUnreadable:
		s.budget.unreadable--
		s.unreadable = true
	case ldActLoginReadable:
		s.unreadable = false
	case ldActLeaseBegin:
		s.budget.leases--
		s.workers[i].leased = true
	case ldActLeaseEnd:
		s.workers[i].leased = false
		m.release(&s, i)
	case ldActOpBegin:
		s.budget.ops--
		s.workers[i].op = action.op
	case ldActOpEnd:
		w := &s.workers[i]
		switch w.op {
		case ldOpClose:
			w.op = ldOpNone
			w.life = ldLifeClosed
			w.alive = false
			w.held = ldSnap{}
			m.targetChanged(&s, i)
			// The registry forgets a session that no longer exists.
			ldDropView(&s, i)
			s.daemon.owed[i] = false
			s.daemon.wake[i] = false
			s.daemon.delivery[i] = nil
			s.daemon.rejection[i] = nil
			s.daemon.failure[i] = modelOpt[ldFailure]{}
			s.daemon.pendingCause[i] = false
			s.daemon.toConclude[i] = modelOpt[ldPass]{}
		case ldOpFence:
			w.op = ldOpNone
			if action.flag {
				s.budget.moves--
				w.life = ldLifeMoved
				s.daemon.owed[i] = false
				// The publication changes; the coordinator's consume and the
				// other profile's pass (OtherPass) settle the session's
				// entry, not this transition.
				m.targetChanged(&s, i)
			} else {
				// The target list changes: the session is wanted again.
				s.daemon.wake[i] = true
				m.targetChanged(&s, i)
			}
		case ldOpNone:
			return last, false
		}
	case ldActPark:
		s.budget.parks--
		w := &s.workers[i]
		w.life = ldLifeParked
		w.alive = false
		ldDropView(&s, i)
		m.targetChanged(&s, i)
	case ldActWake:
		canon := s.canon
		w := &s.workers[i]
		w.life = ldLifeLive
		w.alive = true
		if m.mutant != ldMutantWakeKeepsStaleLogin && canon.ok {
			canonical := ldSnapshot(kind, canon)
			staged, _ := DesiredLogin(m.desiredKind(), &canonical, ldCurBytes(kind, canon))
			snapshot := CredentialSnapshotOf(kind, staged)
			w.held = ldLoginOf(kind, &snapshot)
		}
		var heldG, canonG uint8
		if w.held.ok {
			heldG = w.held.v.g
		}
		if canon.ok {
			canonG = canon.v.g
		}
		if heldG < canonG {
			s.ev.staleWake = true
		}
		s.daemon.wake[i] = true
		m.release(&s, i)
		m.targetChanged(&s, i)
	case ldActRenewBegin:
		s.budget.renew--
		s.renewing = true
		if !s.canon.ok {
			return last, false
		}
		s.validFrom = s.canon.v.g + 1
	case ldActRenewEnd:
		s.renewing = false
		s.canon = modelSome(ldFull(s.validFrom))
		s.daemon.syncNow = true
		s.daemon.ticks = m.ticks
	case ldActRevoke:
		s.budget.revoke--
		if !s.canon.ok {
			return last, false
		}
		s.validFrom = s.canon.v.g + 1
	case ldActWorkerCrash:
		s.budget.workerCrash--
		w := &s.workers[i]
		w.alive = false
		w.turn = ldTurn{}
		w.leased = false
		ldDropView(&s, i)
		// The reply to a request in flight is gone with the worker.
		if flight := s.flights[i]; flight.ok {
			s.flights[i] = modelOpt[ldFlight]{}
			m.complete(&s, i, flight.v, false)
		}
	case ldActWorkerRecover:
		s.workers[i].alive = true
		s.workers[i].restarted = m.mutant == ldMutantRestartCountsAsNewerInput
		m.release(&s, i)
	case ldActDaemonCrash:
		s.budget.crash--
		s.ev.rejected = modelOpt[ldRejected]{}
		d := s.daemon
		daemon := ldDaemon{
			// The new coordinator consumes the publication as it stands.
			stamp:         d.channel,
			channel:       d.channel,
			member:        d.channelMember,
			channelMember: d.channelMember,
			ticks:         m.ticks,
			valued:        d.valued,
		}
		for index := range daemon.jobs {
			daemon.jobs[index] = ldIdleJob
		}
		s.daemon = daemon
		s.flights = [ldS]modelOpt[ldFlight]{}
		for index := range s.workers {
			// Background work the daemon ran is gone.
			s.workers[index].leased = false
		}
	}
	// A legacy copy may retain its original token until the first write.
	if kind.CopiesOmitRefreshToken() {
		for index, w := range s.workers {
			if w.held != last.workers[index].held && w.held.ok && w.held.v.refresh {
				s.ev.introducedRefreshToken = true
			}
		}
	}
	return s, true
}

func ldKeyBool(b *strings.Builder, value bool) {
	if value {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	b.WriteByte(',')
}

func (s ldState) Clone() ldState { return s }
func (s ldState) Key() string {
	var b strings.Builder
	b.Grow(1024)
	var scratch [24]byte
	buf := scratch[:0]
	b.WriteString("canon=")
	buf = strconv.AppendInt(buf[:0], int64(s.canon.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.canon.v.refresh)
	ldKeyBool(&b, s.canon.ok)
	b.WriteByte('\n')
	b.WriteString("validFrom=")
	buf = strconv.AppendInt(buf[:0], int64(s.validFrom), 10)
	b.Write(buf)
	b.WriteByte(',')
	b.WriteByte('\n')
	b.WriteString("renewing=")
	ldKeyBool(&b, s.renewing)
	b.WriteByte('\n')
	b.WriteString("unreadable=")
	ldKeyBool(&b, s.unreadable)
	b.WriteByte('\n')
	b.WriteString("daemon=")
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.published.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.published.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.published.v.login.ok)
	ldKeyBool(&b, s.daemon.published.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.published.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.published.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.published.v.cause.ok)
	ldKeyBool(&b, s.daemon.published.v.error)
	ldKeyBool(&b, s.daemon.published.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.trigger.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.trigger.i), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.pinned.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.v.login.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.pinned.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.pinned.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.v.cause.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.v.error)
	ldKeyBool(&b, s.daemon.passes[0].v.pinned.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.causeOrdinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.outcome.v.token.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.token.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.outcome.v.basis.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.v.login.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.outcome.v.basis.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.outcome.v.basis.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.v.cause.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.v.error)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.basis.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.outcome.v.unchanged.v.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.unchanged.v.v.refresh)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.unchanged.v.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.unchanged.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.pushed)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.pulled)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.failed)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.v.superseded)
	ldKeyBool(&b, s.daemon.passes[0].v.outcome.ok)
	ldKeyBool(&b, s.daemon.passes[0].v.targets[0])
	ldKeyBool(&b, s.daemon.passes[0].v.targets[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.stamps[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[0].v.stamps[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[0].v.registered)
	ldKeyBool(&b, s.daemon.passes[0].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.trigger.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.trigger.i), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.pinned.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.v.login.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.pinned.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.pinned.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.v.cause.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.v.error)
	ldKeyBool(&b, s.daemon.passes[1].v.pinned.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.causeOrdinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.outcome.v.token.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.token.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.outcome.v.basis.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.v.login.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.outcome.v.basis.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.outcome.v.basis.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.v.cause.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.v.error)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.basis.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.outcome.v.unchanged.v.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.unchanged.v.v.refresh)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.unchanged.v.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.unchanged.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.pushed)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.pulled)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.failed)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.v.superseded)
	ldKeyBool(&b, s.daemon.passes[1].v.outcome.ok)
	ldKeyBool(&b, s.daemon.passes[1].v.targets[0])
	ldKeyBool(&b, s.daemon.passes[1].v.targets[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.stamps[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.passes[1].v.stamps[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.passes[1].v.registered)
	ldKeyBool(&b, s.daemon.passes[1].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.stamp[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.stamp[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.retargeted[0])
	ldKeyBool(&b, s.daemon.retargeted[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.channel[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.channel[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.member[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.member[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.channelMember[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.channelMember[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.waiting[0].v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.waiting[0].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.waiting[1].v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.waiting[1].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.ticks), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.owed[0])
	ldKeyBool(&b, s.daemon.owed[1])
	ldKeyBool(&b, s.daemon.wake[0])
	ldKeyBool(&b, s.daemon.wake[1])
	ldKeyBool(&b, s.daemon.pulled)
	ldKeyBool(&b, s.daemon.syncNow)
	for i, entry := range s.daemon.delivery {
		ldKeyBool(&b, entry != nil)
		if entry != nil {
			b.WriteString(entry.target.ProfileID)
			b.WriteString(entry.target.ProfileHome)
			b.WriteByte(',')
			b.Write(strconv.AppendUint(buf[:0], entry.generation, 10))
			b.WriteByte(',')
			b.WriteString(entry.fingerprint)
			b.WriteByte(',')
			ldKeyBool(&b, entry.state == ldPending)
			ldKeyBool(&b, entry.state == ldConfirmedState)
		}
		rejection := s.daemon.rejection[i]
		ldKeyBool(&b, rejection != nil)
		if rejection != nil {
			b.WriteString(rejection.target.ProfileID)
			b.WriteString(rejection.target.ProfileHome)
			b.WriteByte(',')
			b.WriteString(rejection.copyFingerprint)
			b.WriteByte(',')
			b.WriteString(rejection.readBack.Fingerprint)
			b.WriteByte(',')
		}
	}
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.valued[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.valued[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[0].v.held.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[0].v.held.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[0].v.intent.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[0].v.intent.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[0].v.through), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[0].v.moved)
	ldKeyBool(&b, s.daemon.view[0].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[1].v.held.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[1].v.held.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[1].v.intent.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[1].v.intent.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.view[1].v.through), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.view[1].v.moved)
	ldKeyBool(&b, s.daemon.view[1].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[0].v.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[0].v.ordinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[0].v.concl.v.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[0].v.concl.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.failure[0].v.concl.v.renewed)
	ldKeyBool(&b, s.daemon.failure[0].v.concl.ok)
	ldKeyBool(&b, s.daemon.failure[0].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[1].v.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[1].v.ordinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[1].v.concl.v.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.failure[1].v.concl.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.failure[1].v.concl.v.renewed)
	ldKeyBool(&b, s.daemon.failure[1].v.concl.ok)
	ldKeyBool(&b, s.daemon.failure[1].ok)
	ldKeyBool(&b, s.daemon.pendingCause[0])
	ldKeyBool(&b, s.daemon.pendingCause[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].phase.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].phase.next), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].pass), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].cur.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[0].cur.login.v.refresh)
	ldKeyBool(&b, s.daemon.jobs[0].cur.login.ok)
	ldKeyBool(&b, s.daemon.jobs[0].cur.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].cur.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].cur.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[0].cur.cause.ok)
	ldKeyBool(&b, s.daemon.jobs[0].cur.error)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].sess.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[0].sess.v.refresh)
	ldKeyBool(&b, s.daemon.jobs[0].sess.ok)
	ldKeyBool(&b, s.daemon.jobs[0].unchanged)
	ldKeyBool(&b, s.daemon.jobs[0].pulled)
	b.WriteString(s.daemon.jobs[0].reqFp)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].evidence.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[0].evidence.ok)
	ldKeyBool(&b, s.daemon.jobs[0].superseded)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[0].rereads), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].phase.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].phase.next), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].pass), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].cur.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[1].cur.login.v.refresh)
	ldKeyBool(&b, s.daemon.jobs[1].cur.login.ok)
	ldKeyBool(&b, s.daemon.jobs[1].cur.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].cur.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].cur.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[1].cur.cause.ok)
	ldKeyBool(&b, s.daemon.jobs[1].cur.error)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].sess.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[1].sess.v.refresh)
	ldKeyBool(&b, s.daemon.jobs[1].sess.ok)
	ldKeyBool(&b, s.daemon.jobs[1].unchanged)
	ldKeyBool(&b, s.daemon.jobs[1].pulled)
	b.WriteString(s.daemon.jobs[1].reqFp)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].evidence.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.jobs[1].evidence.ok)
	ldKeyBool(&b, s.daemon.jobs[1].superseded)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.jobs[1].rereads), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.reported[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.reported[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.refusal.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.refusal.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.lockedSlot.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.lockedSlot.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.lockedSlot.v.login.ok)
	ldKeyBool(&b, s.daemon.lockedSlot.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.lockedSlot.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.lockedSlot.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.lockedSlot.v.cause.ok)
	ldKeyBool(&b, s.daemon.lockedSlot.v.error)
	ldKeyBool(&b, s.daemon.lockedSlot.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.trigger.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.trigger.i), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.pinned.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.v.login.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.pinned.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.pinned.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.v.cause.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.v.error)
	ldKeyBool(&b, s.daemon.toConclude[0].v.pinned.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.causeOrdinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.outcome.v.token.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.token.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.outcome.v.basis.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.v.login.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.outcome.v.basis.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.outcome.v.basis.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.v.cause.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.v.error)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.basis.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.outcome.v.unchanged.v.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.unchanged.v.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.unchanged.v.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.unchanged.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.pushed)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.pulled)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.failed)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.v.superseded)
	ldKeyBool(&b, s.daemon.toConclude[0].v.outcome.ok)
	ldKeyBool(&b, s.daemon.toConclude[0].v.targets[0])
	ldKeyBool(&b, s.daemon.toConclude[0].v.targets[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.stamps[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[0].v.stamps[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[0].v.registered)
	ldKeyBool(&b, s.daemon.toConclude[0].ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.trigger.kind), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.trigger.i), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.pinned.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.v.login.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.pinned.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.pinned.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.v.cause.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.v.error)
	ldKeyBool(&b, s.daemon.toConclude[1].v.pinned.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.causeOrdinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.outcome.v.token.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.token.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.outcome.v.basis.v.login.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.v.login.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.v.login.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.v.locked)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.outcome.v.basis.v.cause.v.a), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.outcome.v.basis.v.cause.v.b), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.v.cause.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.v.error)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.basis.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.outcome.v.unchanged.v.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.unchanged.v.v.refresh)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.unchanged.v.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.unchanged.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.pushed)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.pulled)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.failed)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.v.superseded)
	ldKeyBool(&b, s.daemon.toConclude[1].v.outcome.ok)
	ldKeyBool(&b, s.daemon.toConclude[1].v.targets[0])
	ldKeyBool(&b, s.daemon.toConclude[1].v.targets[1])
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.stamps[0]), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.daemon.toConclude[1].v.stamps[1]), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.daemon.toConclude[1].v.registered)
	ldKeyBool(&b, s.daemon.toConclude[1].ok)
	b.WriteByte('\n')
	b.WriteString("workers=")
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].life), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].op), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[0].alive)
	ldKeyBool(&b, s.workers[0].leased)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].held.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[0].held.v.refresh)
	ldKeyBool(&b, s.workers[0].held.ok)
	ldKeyBool(&b, s.workers[0].turn.running)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].turn.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].ordinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].lastPrompt), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].failed.v.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].failed.v.accepted), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].failed.v.terminal), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[0].failed.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].withdrawn.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[0].withdrawn.ok)
	ldKeyBool(&b, s.workers[0].hold)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[0].retried), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[0].installedSF)
	ldKeyBool(&b, s.workers[0].restarted)
	ldKeyBool(&b, s.workers[0].alterNext)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].life), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].op), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[1].alive)
	ldKeyBool(&b, s.workers[1].leased)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].held.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[1].held.v.refresh)
	ldKeyBool(&b, s.workers[1].held.ok)
	ldKeyBool(&b, s.workers[1].turn.running)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].turn.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].ordinal), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].lastPrompt), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].failed.v.token), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].failed.v.accepted), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].failed.v.terminal), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[1].failed.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].withdrawn.v), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[1].withdrawn.ok)
	ldKeyBool(&b, s.workers[1].hold)
	buf = strconv.AppendInt(buf[:0], int64(s.workers[1].retried), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.workers[1].installedSF)
	ldKeyBool(&b, s.workers[1].restarted)
	ldKeyBool(&b, s.workers[1].alterNext)
	b.WriteByte('\n')
	b.WriteString("flights=")
	for _, flight := range s.flights {
		b.Write(strconv.AppendInt(buf[:0], int64(flight.v.next), 10))
		b.WriteByte(',')
		ldKeyBool(&b, flight.v.refused)
		ldKeyBool(&b, flight.v.reregistered)
		b.Write(strconv.AppendInt(buf[:0], int64(flight.v.snap.v.g), 10))
		b.WriteByte(',')
		ldKeyBool(&b, flight.v.snap.v.refresh)
		ldKeyBool(&b, flight.v.snap.ok)
		ldKeyBool(&b, flight.ok)
	}
	b.WriteByte('\n')
	b.WriteString("budget=")
	buf = strconv.AppendInt(buf[:0], int64(s.budget.crash), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.workerCrash), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.lost), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.refuse), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.renew), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.revoke), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.turns), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.withdraw), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.configure), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.hold), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.leases), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.ops), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.moves), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.parks), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.refresh), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.alter), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.unreadable), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.retarget), 10)
	b.Write(buf)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.budget.flicker), 10)
	b.Write(buf)
	b.WriteByte(',')
	b.WriteByte('\n')
	b.WriteString("ev=")
	buf = strconv.AppendInt(buf[:0], int64(s.ev.lost), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.ev.sentWhileUnavailable)
	ldKeyBool(&b, s.ev.regressed)
	ldKeyBool(&b, s.ev.falseConfirmation)
	ldKeyBool(&b, s.ev.refusedWithoutEvidence)
	ldKeyBool(&b, s.ev.refusedUntriedToken)
	ldKeyBool(&b, s.ev.refusedAReplacedLogin)
	ldKeyBool(&b, s.ev.retriedIntoBusy)
	ldKeyBool(&b, s.ev.staleWake)
	ldKeyBool(&b, s.ev.jobLooped)
	ldKeyBool(&b, s.ev.introducedRefreshToken)
	ldKeyBool(&b, s.ev.skippedStripPush)
	ldKeyBool(&b, s.ev.registeredForADepartedTarget)
	ldKeyBool(&b, s.ev.repeatedRejectedInstall)
	ldKeyBool(&b, s.ev.lateReplyRejectionRemembered)
	b.WriteString(s.ev.rejected.v.fp)
	b.WriteByte(',')
	buf = strconv.AppendInt(buf[:0], int64(s.ev.rejected.v.readBack.v.g), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.ev.rejected.v.readBack.v.refresh)
	ldKeyBool(&b, s.ev.rejected.v.readBack.ok)
	buf = strconv.AppendInt(buf[:0], int64(s.ev.rejected.v.value), 10)
	b.Write(buf)
	b.WriteByte(',')
	ldKeyBool(&b, s.ev.rejected.ok)
	b.WriteByte('\n')
	return b.String()
}

type ldProperty struct {
	Name      string
	Condition func(ldState) bool
	always    bool
}

func ldInvariant(name string, condition func(ldState) bool) ldProperty {
	return ldProperty{name, condition, true}
}
func ldReachable(name string, condition func(ldState) bool) ldProperty {
	return ldProperty{name, condition, false}
}
func (m ldDelivery) Name() string { return "delivery" }
func (m ldDelivery) Moves(s ldState) iter.Seq2[string, ldState] {
	return func(yield func(string, ldState) bool) {
		for _, action := range m.Actions(s) {
			if next, ok := m.NextState(s, action); ok && !yield(action.String(), next) {
				return
			}
		}
	}
}
func ldTerminal(m ldDelivery, s ldState) bool {
	for _, action := range m.Actions(s) {
		if _, ok := m.NextState(s, action); ok {
			return false
		}
	}
	return true
}
func (m ldDelivery) system() *modelcheck.System[ldState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	for _, p := range m.Properties() {
		if p.always {
			sys.Invariant(p.Name, func(s ldState) error {
				if !p.Condition(s) {
					return fmt.Errorf("property failed")
				}
				return nil
			})
		} else {
			sys.Reachable(p.Name, p.Condition)
		}
	}
	return sys
}
func (m ldDelivery) Properties() []ldProperty {
	lost := func(name string, next ldNext, refused bool) ldProperty {
		return ldReachable(name, func(s ldState) bool {
			return s.ev.lost&ldLostBit(next, refused) != 0
		})
	}
	// owes: the worker still owes the retry the failure asks for.
	owes := func(s *ldState, i int) bool {
		w := &s.workers[i]
		failure := s.daemon.failure[i]
		intent := m.intent(w, true)
		return intent.ok && intent.v.b == failure.v.token &&
			!(w.held.ok && w.held.v.g == failure.v.token) &&
			w.alive && w.life == ldLifeLive
	}
	return []ldProperty{
		ldInvariant("no_request_to_an_unavailable_session", func(s ldState) bool {
			return !s.ev.sentWhileUnavailable
		}),
		ldInvariant("a_push_never_regresses_a_worker", func(s ldState) bool {
			return !s.ev.regressed
		}),
		ldInvariant("confirmation_comes_from_the_worker", func(s ldState) bool {
			return !s.ev.falseConfirmation
		}),
		ldInvariant("a_codex_refusal_names_the_failed_token", func(s ldState) bool { return !s.ev.refusedUntriedToken }),
		ldInvariant("a_refusal_has_locked_evidence_of_the_failed_token", func(s ldState) bool {
			return !s.ev.refusedWithoutEvidence
		}),
		ldInvariant("a_refusal_is_never_of_a_replaced_login", func(s ldState) bool {
			return !s.ev.refusedAReplacedLogin
		}),
		ldInvariant("no_claude_copy_gains_a_refresh_token", func(s ldState) bool {
			return !s.ev.introducedRefreshToken
		}),
		ldInvariant("claude_adoption_requests_a_stripped_push", func(s ldState) bool {
			return !s.ev.skippedStripPush
		}),
		ldInvariant("a_job_settles_without_looping", func(s ldState) bool {
			return !s.ev.jobLooped
		}),
		ldInvariant("a_pass_registers_nothing_for_a_target_the_session_has_left", func(s ldState) bool {
			return !s.ev.registeredForADepartedTarget
		}),
		ldInvariant("a_rejected_install_is_not_sent_again", func(s ldState) bool {
			return !s.ev.repeatedRejectedInstall
		}),
		ldInvariant("a_retry_waits_for_the_gate", func(s ldState) bool {
			return !s.ev.retriedIntoBusy
		}),
		ldInvariant("a_woken_worker_holds_the_current_login", func(s ldState) bool {
			return !s.ev.staleWake
		}),
		ldInvariant("a_deferred_delivery_is_woken_when_the_connection_frees", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if s.daemon.owed[i] && !m.busy(&s.workers[i]) {
					return false
				}
			}
			return true
		}),
		// With a fresh view, a parent is never told to continue a child whose
		// worker still owes the retry.
		ldInvariant("a_child_is_held_while_its_worker_owes_the_retry", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if !s.daemon.failure[i].ok {
					continue
				}
				if !owes(&s, i) || s.daemon.view[i] != modelSome(m.publication(w)) {
					continue
				}
				if !m.waitHeld(m.verdictKind(&s, i)) {
					return false
				}
			}
			return true
		}),
		// The next four hold at rest: when nothing more can happen. The cheap
		// condition is checked first; terminal detection computes every successor.
		// A worker that is connected and has published nothing yet will: the
		// wait for its first view is not "no publication".
		ldInvariant("a_connected_worker_without_a_view_holds_the_child", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if !(!s.daemon.failure[i].ok ||
					s.daemon.view[i].ok ||
					!(w.alive && w.life == ldLifeLive) ||
					m.verdictKind(&s, i) == ldVerdictDeciding) {
					return false
				}
			}
			return true
		}),
		// The same as the fresh-view property, for a view that has not caught
		// up with what the worker holds.
		ldInvariant("a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if !s.daemon.failure[i].ok {
					continue
				}
				if owes(&s, i) && !m.waitHeld(m.verdictKind(&s, i)) {
					return false
				}
			}
			return true
		}),
		ldInvariant("a_worker_that_owes_a_retry_retries", func(s ldState) bool {
			holds := true
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if w.alive && w.life == ldLifeLive && m.retry(w, true) == RetryDecisionSubmit {
					holds = false
				}
			}
			return holds || !ldTerminal(m, s)
		}),
		ldInvariant("sessions_hold_the_newest_login_or_report_a_failure", func(s ldState) bool {
			holds := true
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if w.alive && w.life == ldLifeLive && w.op == ldOpNone && s.canon.ok &&
					w.held != ldDesired(m.kind, s.canon) && s.daemon.reported[i] != ldReportFailed {
					holds = false
				}
			}
			return holds || !ldTerminal(m, s)
		}),
		// At rest, no delivery is still pending for a live, connected
		// session, whatever it holds: a refused install or a request that
		// never reached the worker ends it too.
		ldInvariant("a_delivery_ends", func(s ldState) bool {
			holds := true
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if w.alive && w.life == ldLifeLive && s.daemon.delivery[i] != nil &&
					s.daemon.delivery[i].state == ldPending {
					holds = false
				}
			}
			return holds || !ldTerminal(m, s)
		}),
		ldInvariant("a_childs_wait_ends", func(s ldState) bool {
			holds := true
			for i := 0; i < m.sessions; i++ {
				if s.workers[i].life != ldLifeMoved && m.waitHeld(m.verdictKind(&s, i)) {
					holds = false
				}
			}
			return holds || !ldTerminal(m, s)
		}),
		// The same, for a child whose session moved to another profile after
		// its turn failed (#1837).
		ldInvariant("a_moved_childs_wait_ends", func(s ldState) bool {
			holds := true
			for i := 0; i < m.sessions; i++ {
				if s.workers[i].life == ldLifeMoved && m.waitHeld(m.verdictKind(&s, i)) {
					holds = false
				}
			}
			return holds || !ldTerminal(m, s)
		}),
		// A fault fired when its budget is spent.
		ldReachable("daemon_crash_fired", func(s ldState) bool {
			return s.budget.crash < m.budget.crash
		}),
		ldReachable("worker_crash_fired", func(s ldState) bool {
			return s.budget.workerCrash < m.budget.workerCrash
		}),
		lost("reply_lost_state", ldNextState, false),
		lost("reply_lost_install", ldNextPush, false),
		lost("reply_lost_read", ldNextPull, false),
		lost("refusal_lost_state", ldNextState, true),
		lost("refusal_lost_install", ldNextPush, true),
		lost("refusal_lost_read", ldNextPull, true),
		ldReachable("a_push_is_confirmed_by_the_worker", func(s ldState) bool {
			// The newest login was delivered and the worker reported it.
			if !(s.canon.ok && s.canon.v.g > 1) {
				return false
			}
			for i := 0; i < m.sessions; i++ {
				delivery := s.daemon.delivery[i]
				if delivery != nil && delivery.state == ldConfirmedState &&
					delivery.fingerprint == ldFp(m.kind, s.canon) &&
					s.workers[i].held == ldDesired(m.kind, s.canon) {
					return true
				}
			}
			return false
		}),
		ldReachable("a_legacy_claude_copy_is_adopted_and_stripped", func(s ldState) bool {
			initial := m.held[0]
			return m.kind.CopiesOmitRefreshToken() && initial.ok && initial.v.refresh &&
				s.canon == initial && s.workers[0].held == ldStripped(initial.v.g)
		}),
		ldReachable("a_pulled_login_is_adopted", func(s ldState) bool {
			var initial uint8
			if m.canon.ok {
				initial = m.canon.v.g
			}
			return s.canon.ok && s.canon.v.g > initial
		}),
		ldReachable("a_deferred_delivery_is_woken", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if s.daemon.wake[i] && s.daemon.reported[i] == ldReportDeferred {
					return true
				}
			}
			return false
		}),
		ldReachable("admission_defers_a_lifecycle_session", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				w := &s.workers[i]
				if s.daemon.reported[i] == ldReportDeferred && w.alive && !w.leased {
					return true
				}
			}
			return false
		}),
		ldReachable("a_pass_outlives_its_sessions_profile", func(s ldState) bool {
			for _, pass := range s.daemon.passes {
				if !pass.ok || pass.v.registered {
					continue
				}
				for i := 0; i < m.sessions; i++ {
					if pass.v.targets[i] && s.workers[i].life == ldLifeMoved {
						return true
					}
				}
			}
			return false
		}),
		ldReachable("a_late_rejection_is_remembered_after_reregistration", func(s ldState) bool {
			return s.ev.lateReplyRejectionRemembered
		}),
		ldReachable("a_rejected_install_is_remembered", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if s.daemon.rejection[i] != nil {
					return true
				}
			}
			return false
		}),
		ldReachable("an_unreadable_login_is_read", func(s ldState) bool {
			return s.daemon.published.ok && s.daemon.published.v.error
		}),
		ldReachable("two_passes_run_at_once", func(s ldState) bool {
			return s.daemon.passes[0].ok && s.daemon.passes[1].ok
		}),
		ldReachable("a_refusal_is_recorded", func(s ldState) bool {
			return s.daemon.refusal.ok
		}),
		ldReachable("a_worker_retries_its_failed_turn", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if s.workers[i].retried > 0 {
					return true
				}
			}
			return false
		}),
		ldReachable("a_child_waits_for_its_workers_retry", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if m.verdictKind(&s, i) == ldVerdictRetryOwed {
					return true
				}
			}
			return false
		}),
		ldReachable("a_child_is_released_after_a_renewal", func(s ldState) bool {
			for i := 0; i < m.sessions; i++ {
				if m.verdictKind(&s, i) == ldVerdictRenewed {
					return true
				}
			}
			return false
		}),
	}
}

// faultWitnesses are the fault witnesses this scenario must reach, derived
// from what it can do: both crashes, a lost reply for each kind of request it
// can send, and a lost refusal for each kind that can be refused.
func (m ldDelivery) faultWitnesses() []string {
	b := &m.budget
	witnesses := []string{"daemon_crash_fired", "worker_crash_fired", "reply_lost_state"}
	// A newer legacy Claude copy needs both a pull and a stripped push.
	pushes := b.renew > 0 || m.renewing
	pulls := b.refresh > 0
	for i := 0; i < m.sessions; i++ {
		if m.held[i] != ldDesired(m.kind, m.canon) {
			pushes = true
		}
		if m.held[i].ok && m.held[i].v.refresh && m.held[i].v.g > m.canon.v.g {
			pulls = true
		}
	}
	if pushes {
		witnesses = append(witnesses, "reply_lost_install")
	}
	if pulls {
		witnesses = append(witnesses, "reply_lost_read")
	}
	if b.refuse > 0 {
		witnesses = append(witnesses, "refusal_lost_state")
		if pushes {
			witnesses = append(witnesses, "refusal_lost_install")
		}
		if pulls {
			witnesses = append(witnesses, "refusal_lost_read")
		}
	}
	return witnesses
}

// ---- tests -----------------------------------------------------------------

func ldRun(model ldDelivery) modelcheck.Result[ldState] {
	return model.system().Explore(modelcheck.Options{})
}

// ldKnownDefects are the properties that production does not satisfy yet;
// each has a known-defect test below.
var ldKnownDefects = []string{"a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view"}

// ldRequiredWitnesses are the reachability witnesses a scenario must reach,
// besides its faults.
func ldRequiredWitnesses(name string) []string {
	switch name {
	case "renewal":
		return []string{"a_push_is_confirmed_by_the_worker", "a_deferred_delivery_is_woken"}
	case "lifecycle":
		return []string{"admission_defers_a_lifecycle_session"}
	case "failure":
		return []string{
			"a_worker_retries_its_failed_turn",
			"a_child_waits_for_its_workers_retry",
			"a_child_is_released_after_a_renewal",
		}
	case "refusal":
		return []string{"a_refusal_is_recorded"}
	case "legacy_claude":
		return []string{"a_legacy_claude_copy_is_adopted_and_stripped"}
	case "pull":
		return []string{"a_pulled_login_is_adopted"}
	case "overlap":
		return []string{"two_passes_run_at_once"}
	case "stale_pass":
		return []string{"a_pass_outlives_its_sessions_profile"}
	case "mismatch":
		return []string{"a_rejected_install_is_remembered", "an_unreadable_login_is_read"}
	case "configure":
		return []string{"a_worker_retries_its_failed_turn"}
	case "returning_in_flight":
		return []string{"a_late_rejection_is_remembered_after_reregistration"}
	case "lagging", "returning_rejection":
		return []string{"a_rejected_install_is_remembered"}
	}
	return nil
}

func ldCheckScenario(t *testing.T, name string, scenario ldScenarioFn) {
	t.Helper()
	model := scenario(ldMutantNone)
	properties := model.Properties()
	faults := model.faultWitnesses()
	res := ldRun(model)
	if res.Truncated {
		t.Fatal("scenario exploration truncated")
	}
	if v, found := res.Violation("acyclic"); found {
		t.Fatal(modelcheck.FormatViolation(v))
	}
	for _, property := range properties {
		if !property.always || cuContains(ldKnownDefects, property.Name) {
			continue
		}
		if v, found := res.Violation(property.Name); found {
			t.Fatalf("scenario %s: %s", name, modelcheck.FormatViolation(v))
		}
	}
	required := ldRequiredWitnesses(name)
	for _, witness := range append(append([]string(nil), faults...), required...) {
		if _, found := res.Witness(witness); !found {
			t.Errorf("scenario %s never reaches %s", name, witness)
		}
	}
	t.Logf("%s: %d states, %d edges; witnesses %v and %v", name, res.States, res.Edges, faults, required)
}

func TestLoginDeliveryMachineRenewalScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "renewal", ldRenewal)
}

func TestLoginDeliveryMachineLifecycleScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "lifecycle", ldLifecycle)
}

func TestLoginDeliveryMachineFanoutScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "fanout", ldFanout)
}

func TestLoginDeliveryMachineFanoutSecondScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "fanout_second", ldFanoutSecond)
}

func TestLoginDeliveryMachineWithdrawalScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "withdrawal", ldWithdrawal)
}

func TestLoginDeliveryMachineRaceScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "race", ldRace)
}

func TestLoginDeliveryMachineReturnUnreadableScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "return_unreadable", ldReturnUnreadable)
}

func TestLoginDeliveryMachineLaggingScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "lagging", ldLagging)
}

func TestLoginDeliveryMachineReturningInFlightScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "returning_in_flight", ldReturningInFlight)
}

func TestLoginDeliveryMachineLaggingMembershipScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "lagging_membership", ldLaggingMembership)
}

func TestLoginDeliveryMachineReturningRejectionScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "returning_rejection", ldReturningRejection)
}

func TestLoginDeliveryMachineMismatchScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "mismatch", ldMismatch)
}

func TestLoginDeliveryMachineStalePassScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "stale_pass", ldStalePass)
}

func TestLoginDeliveryMachineOverlapScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "overlap", ldOverlap)
}

func TestLoginDeliveryMachineConfigureScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "configure", ldConfigure)
}

func TestLoginDeliveryMachineEvidenceScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "evidence", ldEvidence)
}

func TestLoginDeliveryMachineProfileMoveScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "profile_move", ldProfileMove)
}

func TestLoginDeliveryMachineFailureScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "failure", ldFailureScenario)
}

func TestLoginDeliveryMachineRefusalScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "refusal", ldRefusal)
}

func TestLoginDeliveryMachineLegacyClaudeScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "legacy_claude", ldLegacyClaude)
}

// ldOn is scenario for another harness whose copies omit the refresh token.
// ldOn runs the same delivery and retry scenarios for both stripped login formats.
func ldOn(kind HarnessKind, scenario ldScenarioFn) ldScenarioFn {
	return func(mutant ldMutant) ldDelivery {
		model := scenario(mutant)
		model.kind = kind
		return model
	}
}

// ldDeliveryScenarios are the scenarios of a delivery that must hold for every
// harness whose copies omit the refresh token (#1874): a stripped copy and
// its profile are one login, a delivery the worker acknowledges settles, a
// rejected install is remembered, a legacy copy that still holds the grant is
// converged and a stripped copy never gains one.
var ldDeliveryScenarios = []struct {
	name     string
	scenario ldScenarioFn
}{
	{"renewal", ldRenewal},
	{"fanout", ldFanout},
	{"return_unreadable", ldReturnUnreadable},
	{"mismatch", ldMismatch},
	{"returning_rejection", ldReturningRejection},
	{"returning_in_flight", ldReturningInFlight},
	{"lagging", ldLagging},
	{"legacy_claude", ldLegacyClaude},
}

func TestLoginDeliveryMachineCodexIsCheckedAsAStrippedHarness(t *testing.T) {
	t.Parallel()
	for _, row := range ldDeliveryScenarios {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ldCheckScenario(t, row.name, ldOn(HarnessKindCodex, row.scenario))
		})
	}
	// The stripping rules are the production ones: a policy that keeps the
	// grant in a Codex copy, or an adoption that is not followed by the
	// stripped push, is found on Codex as it is on Claude.
	ldCheckCodexMutants(t, ldMutantDesiredKeepsRefreshToken, ldMutantPulledAfterAdoption)
}

func ldCheckCodexMutants(t *testing.T, mutants ...ldMutant) {
	t.Helper()
	for _, mutant := range mutants {
		ran := false
		for _, row := range ldMutants {
			if row.mutant != mutant {
				continue
			}
			ran = true
			t.Run(fmt.Sprintf("%v", mutant), func(t *testing.T) {
				t.Parallel()
				res := ldOn(HarnessKindCodex, ldScenarioNamed(row.scenario))(mutant).system().
					Explore(modelcheck.Options{StopOnProperty: row.property})
				if _, found := res.Violation(row.property); !found {
					t.Fatalf("%v did not violate %s on Codex", mutant, row.property)
				}
			})
		}
		if !ran {
			t.Fatalf("no mutant row for %v", mutant)
		}
	}
}

// ldRetryScenarios are the scenarios about a failed turn's retry: the worker
// owes one for every harness whose copies omit the refresh token, so each
// holds for Codex as it does for Claude (#1899).
var ldRetryScenarios = []struct {
	name     string
	scenario ldScenarioFn
}{
	{"failure", ldFailureScenario},
	{"refusal", ldRefusal},
	{"evidence", ldEvidence},
	{"profile_move", ldProfileMove},
	{"withdrawal", ldWithdrawal},
	{"configure", ldConfigure},
}

func TestLoginDeliveryMachineCodexRetryScenarios(t *testing.T) {
	t.Parallel()
	for _, row := range ldRetryScenarios {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ldCheckScenario(t, row.name, ldOn(HarnessKindCodex, row.scenario))
		})
	}
	ldCheckCodexMutants(t, ldMutantClaudeOnlyHold, ldMutantRefuseUntriedToken,
		ldMutantRetryOnlyOnInstall, ldMutantWithdrawalBeforePromptBlocksRetry, ldMutantRestartCountsAsNewerInput,
		ldMutantGateIgnoresSteerHold, ldMutantDaemonPredictsRetry, ldMutantViewFieldsRecordedSeparately,
		ldMutantPublishIntentOnlyWhenGateOpen, ldMutantRetryOwedIgnored)
}

// RetryIntentOf owes a retry for exactly the harnesses whose copies omit the
// refresh token, whichever of them it is.
func TestRetryIntentOfFollowsWhetherCopiesOmitTheRefreshToken(t *testing.T) {
	t.Parallel()
	for _, kind := range []HarnessKind{HarnessKindClaude, HarnessKindCodex, HarnessKindKimi, HarnessKindMuse} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			token := "rejected"
			terminal := uint64(2)
			record := RetryIntentOf(&IntentFacts{
				CopiesOmitRefreshToken: kind.CopiesOmitRefreshToken(),
				Completion: &CompletionFacts{
					TerminalOrdinal:  &terminal,
					AcceptedOrdinal:  1,
					AuthFailureToken: &token,
				},
			})
			if owed := kind.CopiesOmitRefreshToken(); (record != nil) != owed {
				t.Fatalf("%s: intent = %v, want owed = %t", kind, record, owed)
			}
			if record != nil && (record.Ordinal != 2 || record.Rejected != token) {
				t.Fatalf("%s: intent = %+v", kind, record)
			}
		})
	}
}

func TestLoginDeliveryMachinePullScenario(t *testing.T) {
	t.Parallel()
	ldCheckScenario(t, "pull", ldPull)
}

// Deeper bounds: both sessions may fail, lease and be refused, with the
// faults of the base run. Explores up to a cap and checks every property on
// what it reached. Rust: #[ignore = "deeper bounds; run with --ignored"]. It
// runs when MJ_RUN_IGNORED_TESTS=1 asks for it, as `cargo test -- --ignored`
// does.
func TestLoginDeliveryMachineDeep(t *testing.T) {
	t.Parallel()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip("deeper bounds; run with MJ_RUN_IGNORED_TESTS=1, as Rust's --ignored")
	}
	model := ldFanout(ldMutantNone)
	model.faulty = 2
	model.budget.leases = 1
	model.budget.refuse = 1
	res := model.system().Explore(modelcheck.Options{MaxStates: 5_000_000})
	for _, property := range model.Properties() {
		if property.always && !cuContains(ldKnownDefects, property.Name) {
			if v, found := res.Violation(property.Name); found {
				t.Error(modelcheck.FormatViolation(v))
			}
		}
	}
	t.Logf("deep: %d states, %d edges", res.States, res.Edges)
}

// No scenario or test can turn a fault off: the model refuses to start.
func TestLoginDeliveryMachineRefusesAModelWithAFaultOff(t *testing.T) {
	t.Parallel()
	model := ldRenewal(ldMutantNone)
	model.budget.lost = 0
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("a model with a fault off was not refused")
		}
		if text := fmt.Sprint(recovered); !ldContains(text, "may not disable a fault") {
			t.Fatalf("unexpected panic: %v", recovered)
		}
	}()
	_ = model.InitStates()
}

func ldContains(text, part string) bool {
	for i := 0; i+len(part) <= len(text); i++ {
		if text[i:i+len(part)] == part {
			return true
		}
	}
	return false
}

// ldMutantRow is one mutant per catalogued defect that a pure decision can
// express. Each runs on the smallest scenario that shows it, stops at the
// first counterexample, and the property it breaks is the one the defect's
// fix protects. One test runs each, and the list the enforcement test reads.
type ldMutantRow struct {
	mutant   ldMutant
	scenario string
	property string
}

var ldMutants = []ldMutantRow{
	{ldMutantClaudeOnlyHold, "failure", "a_child_is_held_while_its_worker_owes_the_retry"},
	{ldMutantRefuseUntriedToken, "failure", "a_codex_refusal_names_the_failed_token"},
	{ldMutantAdmissionIgnoresLifecycle, "lifecycle", "no_request_to_an_unavailable_session"},
	{ldMutantLifecycleSkipsConnectionWait, "lifecycle", "no_request_to_an_unavailable_session"},
	{ldMutantNoWakeOnRelease, "renewal", "a_deferred_delivery_is_woken_when_the_connection_frees"},
	{ldMutantWakeKeepsStaleLogin, "lifecycle", "a_woken_worker_holds_the_current_login"},
	{ldMutantConcludeOnPush, "renewal", "confirmation_comes_from_the_worker"},
	{ldMutantRegistrationIgnoresView, "renewal", "a_delivery_ends"},
	{ldMutantFailedDeliveryStaysPending, "renewal", "a_delivery_ends"},
	{ldMutantNoViewMeansNoPublication, "failure", "a_connected_worker_without_a_view_holds_the_child"},
	{ldMutantStaleRereadSession, "race", "a_job_settles_without_looping"},
	{ldMutantDesiredKeepsRefreshToken, "renewal", "no_claude_copy_gains_a_refresh_token"},
	{ldMutantPulledAfterAdoption, "legacy_claude", "claude_adoption_requests_a_stripped_push"},
	{ldMutantOtherProfileViewIgnored, "profile_move", "a_moved_childs_wait_ends"},
	{ldMutantUnreadableDoesNotRegister, "return_unreadable", "a_delivery_ends"},
	{ldMutantPassReadsNewerPublication, "lagging", "a_rejected_install_is_not_sent_again"},
	{ldMutantUnreadableClearsMismatch, "mismatch", "a_rejected_install_is_not_sent_again"},
	{ldMutantRegisterClearsRejection, "returning_rejection", "a_rejected_install_is_not_sent_again"},
	{ldMutantEvidenceNeedsGeneration, "returning_in_flight", "a_rejected_install_is_not_sent_again"},
	{ldMutantNewerEntryDropsEvidence, "returning_in_flight", "a_rejected_install_is_not_sent_again"},
	{ldMutantEmptyEntrySkipsTheRule, "stale_pass", "a_pass_registers_nothing_for_a_target_the_session_has_left"},
	{ldMutantSettleUnconditionally, "stale_pass", "a_pass_registers_nothing_for_a_target_the_session_has_left"},
	{ldMutantSkipWithoutSettling, "profile_move", "a_moved_childs_wait_ends"},
	{ldMutantPinnedLoginDelivered, "overlap", "a_refusal_is_never_of_a_replaced_login"},
	{ldMutantPassReusesStaleReading, "renewal", "sessions_hold_the_newest_login_or_report_a_failure"},
	{ldMutantWorkerInstallsUnconditionally, "race", "a_push_never_regresses_a_worker"},
	{ldMutantFailedTokenJudgedCurrent, "failure", "a_refusal_has_locked_evidence_of_the_failed_token"},
	{ldMutantUnlockedEvidenceAccepted, "evidence", "a_refusal_has_locked_evidence_of_the_failed_token"},
	{ldMutantSharedEvidenceSlot, "refusal", "a_refusal_has_locked_evidence_of_the_failed_token"},
	{ldMutantRetryOnlyOnInstall, "failure", "a_worker_that_owes_a_retry_retries"},
	{ldMutantWithdrawalBeforePromptBlocksRetry, "configure", "a_worker_that_owes_a_retry_retries"},
	{ldMutantRestartCountsAsNewerInput, "failure", "a_worker_that_owes_a_retry_retries"},
	{ldMutantGateIgnoresSteerHold, "failure", "a_retry_waits_for_the_gate"},
	{ldMutantDaemonPredictsRetry, "withdrawal", "a_childs_wait_ends"},
	{ldMutantViewFieldsRecordedSeparately, "failure", "a_childs_wait_ends"},
	{ldMutantPublishIntentOnlyWhenGateOpen, "failure", "a_child_is_held_while_its_worker_owes_the_retry"},
	{ldMutantRetryOwedIgnored, "failure", "a_child_is_held_while_its_worker_owes_the_retry"},
}

func ldScenarioNamed(name string) ldScenarioFn {
	switch name {
	case "renewal":
		return ldRenewal
	case "fanout":
		return ldFanout
	case "fanout_second":
		return ldFanoutSecond
	case "lifecycle":
		return ldLifecycle
	case "failure":
		return ldFailureScenario
	case "refusal":
		return ldRefusal
	case "overlap":
		return ldOverlap
	case "stale_pass":
		return ldStalePass
	case "mismatch":
		return ldMismatch
	case "returning_rejection":
		return ldReturningRejection
	case "returning_in_flight":
		return ldReturningInFlight
	case "lagging_membership":
		return ldLaggingMembership
	case "return_unreadable":
		return ldReturnUnreadable
	case "lagging":
		return ldLagging
	case "withdrawal":
		return ldWithdrawal
	case "configure":
		return ldConfigure
	case "legacy_claude":
		return ldLegacyClaude
	case "pull":
		return ldPull
	case "race":
		return ldRace
	case "evidence":
		return ldEvidence
	case "profile_move":
		return ldProfileMove
	}
	panic("no scenario " + name)
}

func ldCheckMutant(t *testing.T, mutant ldMutant, scenario, property string) {
	t.Helper()
	res := ldScenarioNamed(scenario)(mutant).system().Explore(modelcheck.Options{StopOnProperty: property})
	v, found := res.Violation(property)
	if !found {
		t.Fatalf("%v did not violate %s (truncated=%v)", mutant, property, res.Truncated)
	}
	t.Logf("%v -> %s (%s): %s", mutant, property, scenario, modelcheck.FormatViolation(v))
}

// ldMutantTest runs the table row of mutant.
func ldMutantTest(t *testing.T, mutant ldMutant) {
	t.Helper()
	ran := false
	for _, row := range ldMutants {
		if row.mutant == mutant {
			ldCheckMutant(t, row.mutant, row.scenario, row.property)
			ran = true
		}
	}
	if !ran {
		t.Fatalf("no mutant row for %v", mutant)
	}
}

func TestLoginDeliveryMachineMutantAdmissionIgnoresLifecycle(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantAdmissionIgnoresLifecycle)
}

func TestLoginDeliveryMachineMutantLifecycleSkipsConnectionWait(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantLifecycleSkipsConnectionWait)
}

func TestLoginDeliveryMachineMutantNoWakeOnRelease(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantNoWakeOnRelease)
}

func TestLoginDeliveryMachineMutantWakeKeepsStaleLogin(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantWakeKeepsStaleLogin)
}

func TestLoginDeliveryMachineMutantConcludeOnPush(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantConcludeOnPush)
}

func TestLoginDeliveryMachineMutantRegistrationIgnoresView(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantRegistrationIgnoresView)
}

func TestLoginDeliveryMachineMutantFailedDeliveryStaysPending(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantFailedDeliveryStaysPending)
}

func TestLoginDeliveryMachineMutantNoViewMeansNoPublication(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantNoViewMeansNoPublication)
}

func TestLoginDeliveryMachineMutantStaleRereadSession(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantStaleRereadSession)
}

func TestLoginDeliveryMachineMutantPulledAfterAdoption(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantPulledAfterAdoption)
}

func TestLoginDeliveryMachineMutantDesiredKeepsRefreshToken(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantDesiredKeepsRefreshToken)
}

func TestLoginDeliveryMachineMutantOtherProfileViewIgnored(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantOtherProfileViewIgnored)
}

func TestLoginDeliveryMachineMutantUnreadableDoesNotRegister(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantUnreadableDoesNotRegister)
}

func TestLoginDeliveryMachineMutantPassReadsNewerPublication(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantPassReadsNewerPublication)
}

func TestLoginDeliveryMachineMutantUnreadableClearsMismatch(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantUnreadableClearsMismatch)
}

func TestLoginDeliveryMachineMutantRegisterClearsRejection(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantRegisterClearsRejection)
}

func TestLoginDeliveryMachineMutantEvidenceNeedsGeneration(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantEvidenceNeedsGeneration)
}

func TestLoginDeliveryMachineMutantNewerEntryDropsEvidence(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantNewerEntryDropsEvidence)
}

func TestLoginDeliveryMachineMutantEmptyEntrySkipsTheRule(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantEmptyEntrySkipsTheRule)
}

func TestLoginDeliveryMachineMutantSettleUnconditionally(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantSettleUnconditionally)
}

func TestLoginDeliveryMachineMutantSkipWithoutSettling(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantSkipWithoutSettling)
}

func TestLoginDeliveryMachineMutantPinnedLoginDelivered(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantPinnedLoginDelivered)
}

func TestLoginDeliveryMachineMutantPassReusesStaleReading(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantPassReusesStaleReading)
}

func TestLoginDeliveryMachineMutantWorkerInstallsUnconditionally(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantWorkerInstallsUnconditionally)
}

func TestLoginDeliveryMachineMutantFailedTokenJudgedCurrent(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantFailedTokenJudgedCurrent)
}

func TestLoginDeliveryMachineMutantUnlockedEvidenceAccepted(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantUnlockedEvidenceAccepted)
}

func TestLoginDeliveryMachineMutantSharedEvidenceSlot(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantSharedEvidenceSlot)
}

func TestLoginDeliveryMachineMutantRetryOnlyOnInstall(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantRetryOnlyOnInstall)
}

func TestLoginDeliveryMachineMutantWithdrawalBeforePromptBlocksRetry(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantWithdrawalBeforePromptBlocksRetry)
}

func TestLoginDeliveryMachineMutantRestartCountsAsNewerInput(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantRestartCountsAsNewerInput)
}

func TestLoginDeliveryMachineMutantGateIgnoresSteerHold(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantGateIgnoresSteerHold)
}

func TestLoginDeliveryMachineMutantDaemonPredictsRetry(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantDaemonPredictsRetry)
}

func TestLoginDeliveryMachineMutantViewFieldsRecordedSeparately(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantViewFieldsRecordedSeparately)
}

func TestLoginDeliveryMachineMutantPublishIntentOnlyWhenGateOpen(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantPublishIntentOnlyWhenGateOpen)
}

func TestLoginDeliveryMachineMutantRetryOwedIgnored(t *testing.T) {
	t.Parallel()
	ldMutantTest(t, ldMutantRetryOwedIgnored)
}

// 1b0779596: with no refusal ever concluded, the registry never records one.
// The property is a reachability witness, so the mutant makes it
// unreachable.
func TestLoginDeliveryMachineNoRefusalConcludedMutant(t *testing.T) {
	t.Parallel()
	bad := ldRun(ldRefusal(ldMutantNoRefusalConcluded))
	if bad.Truncated {
		t.Fatal("mutant exploration truncated")
	}
	if _, ok := bad.Witness("a_refusal_is_recorded"); ok {
		t.Fatal("mutant unexpectedly recorded refusal")
	}
	if _, ok := bad.Violation("a_refusal_is_recorded"); !ok {
		t.Fatal("missing unreachable violation")
	}
	good := ldRun(ldRefusal(ldMutantNone))
	if good.Truncated {
		t.Fatal("exploration truncated")
	}
	if _, ok := good.Witness("a_refusal_is_recorded"); !ok {
		t.Fatal("missing refusal witness")
	}
}

// ldNoMutant: properties no mutant can break through a production decision,
// with the reason.
var ldNoMutant = [][2]string{}

// Mutants listed above, by the property each breaks.
func TestLoginDeliveryMachineEveryPropertyHasAMutantAKnownDefectOrAReason(t *testing.T) {
	t.Parallel()
	covered := func(name string) bool {
		for _, row := range ldMutants {
			if row.property == name {
				return true
			}
		}
		return false
	}
	for _, property := range ldRenewal(ldMutantNone).Properties() {
		if !property.always {
			continue
		}
		name := property.Name
		excused := false
		for _, entry := range ldNoMutant {
			if entry[0] == name {
				excused = true
			}
		}
		if !covered(name) && !cuContains(ldKnownDefects, name) && !excused {
			t.Errorf("property %s has no mutant, known defect or listed reason", name)
		}
	}
}

// #1838, a known limit: any failed step of a delivery (a lost or refused
// reply, a dead connection) concludes the delivery as "not delivered", but
// the worker may already hold the renewed login, and its view lags until its
// next publication. In that window the parent reads Unrefused for a child
// whose worker will retry the turn itself, and is told to continue it. The
// window closes at the worker's next publication.
func TestLoginDeliveryMachineKnownDefectAFailedDeliveryReleasesTheChild(t *testing.T) {
	t.Parallel()
	model := ldFailureScenario(ldMutantNone)
	res := ldRun(model)
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	v, ok := res.Violation("a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view")
	if !ok {
		t.Fatal("missing known defect")
	}
	t.Logf("failed delivery releases the child: %s", modelcheck.FormatViolation(v))
}

// ldRFC3339 is chrono's `to_rfc3339()` of a UTC timestamp in milliseconds.
func ldRFC3339(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05+00:00")
}
