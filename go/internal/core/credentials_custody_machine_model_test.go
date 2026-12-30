// Port of mj-core/src/credentials/custody_machine/model.rs.
//
// Bounded model of where a session's login lives and how a grant survives the
// end of its staged home, run under every ordering of daemon crashes, worker
// crashes, lost replies, harness refreshes, stop paths, an in-place Move with
// its reload write-ahead log, and the daemon's drain of retired receipts.
//
// A grant is (owner profile, generation); a higher generation is fresher, and
// each refresh issues the next one (the rotating refresh token: older
// generations are spent). The invariant that carries most of the model is
// newest_grant_is_held: the newest grant ever issued for a profile is always
// held by something durable, namely the profile's own login, a staged copy,
// or a receipt the daemon has authority to adopt.
//
// Every decision the production code makes with the pure functions of the
// custody machine is made here with the same functions: LoginCustody,
// HarvestDecision, Authorize, ReceiptPlanOf, PageAdvances,
// ScanEnd.ProvesAbsence, RestorePlanOf, AckPlanOf and Reconcile. The Move's
// phase is the real MovePhase. Mutants replace one decision with the defect a
// past fix removed.
//
// Environment assumptions are parameters: cuWrite says whether a harness that
// refreshes through a link keeps the link (Codex 0.170.0 resolves the link and
// renames onto its target; see
// `.agents/docs/login-model/codex-auth-behaviour.md`).
//
// Not modelled, and why: G6-1 to G6-5, G6-8 to G6-10, G7-8, G7-9 and G9-1/2
// depend on a filesystem, Keychain, SSH script or SQLite fixture and are
// covered there; the equal-freshness tie of RestorePlanOf needs two byte
// strings per generation and is one branch of that function; G7-5's process
// group confirmation is the worker's own and is the Reap step here.

package core

import (
	"fmt"
	"iter"
	"slices"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"strings"
	"sync"
	"testing"
)

const (
	cuA uint8 = 0
	cuB uint8 = 1
	// cuOps: receipt and row slots: two earlier Moves and this one.
	cuOps          = 3
	cuMoveID uint8 = 2
)

type cuMutant int

const (
	cuMutantNone cuMutant = iota
	// d2dd84dfd (#1698): capture after the overlay replaced the home.
	cuMutantCaptureAfterOverlay
	// d2dd84dfd (#1699): only Codex copies are captured.
	cuMutantCaptureOnlyCodex
	// d2dd84dfd: the source bridge is read before it is reaped.
	cuMutantCaptureBeforeReap
	// 1d2e6a6cc: recovery captures again, from a partly promoted home.
	cuMutantRecaptureOnRollForward
	// a19b9a018 (#1633): the park does not harvest.
	cuMutantParkSkipsHarvest
	// e2c147489 (#1638): the pull ignores which profile the home names.
	cuMutantHarvestIgnoresOwnership
	// e2c147489 (#1638): a Move stages the destination into the live home
	// before the worker admits the restart.
	cuMutantStageBeforeAdmission
	// 4dab0fc61 (#1638): sync ignores the in-place Move fence.
	cuMutantSyncIgnoresFence
	// aa5a55bad: a credential install lands during the reload hold.
	cuMutantInstallIgnoresHold
	// 1a18fa0c3: acknowledgement deletes whatever receipt is there.
	cuMutantAckUnconditional
	// 1a18fa0c3: a backlog larger than a page is read as one page.
	cuMutantSinglePageScan
	// 1a18fa0c3: a scan that could not list is read as a complete one.
	cuMutantPruneOnDeferredScan
	// 1a18fa0c3: pruning goes on after an acknowledgement failed.
	cuMutantPruneAfterRpcFailure
	// 1a18fa0c3: restoration writes through a link.
	cuMutantRestoreFollowsLink
	// 1a18fa0c3: restoration replaces a newer destination.
	cuMutantRestoreOverNewer
	// d8d8a3ab2 (#1698-#1700): the receipt's own identity authorizes it.
	cuMutantAuthorizeByWorkerIdentity
	// The daemon's row is cleared before the acknowledgement.
	cuMutantClearRowBeforeAck
	// d8d8a3ab2: a row is pruned while its Move is still active.
	cuMutantPruneIgnoresMoveActive
	// 4d9935b5b (#1322): the pull's scheme comes from a second, stale source.
	cuMutantSkipFromSecondSource
	// 118d1468d / 4b4e1e27c: an inline-key provider counts as a native login.
	cuMutantInlineKeyIsNativeLogin
	// 2887e7e71 / 039633bb6: custody is read from the harness, not the file.
	cuMutantCustodyIgnoresObservation
	// An earlier observation of a link overrides a fresh read of a regular
	// file (the OR of the two, as the sync's skip rule had it).
	cuMutantStaleObservationOverrides
	// 039633bb6: a push is written through a link.
	cuMutantWriteThroughLink
	// c71a01253 (#1632): a profile with no login file is eligible.
	cuMutantEligibleWithoutFile
	// 997ff2490: an absent login file is read as a ChatGPT login.
	cuMutantAbsentLoginIsChatGpt
)

var cuMutantNames = [...]string{
	"None", "CaptureAfterOverlay", "CaptureOnlyCodex", "CaptureBeforeReap",
	"RecaptureOnRollForward", "ParkSkipsHarvest", "HarvestIgnoresOwnership",
	"StageBeforeAdmission", "SyncIgnoresFence", "InstallIgnoresHold",
	"AckUnconditional", "SinglePageScan", "PruneOnDeferredScan",
	"PruneAfterRpcFailure", "RestoreFollowsLink", "RestoreOverNewer",
	"AuthorizeByWorkerIdentity", "ClearRowBeforeAck", "PruneIgnoresMoveActive",
	"SkipFromSecondSource", "InlineKeyIsNativeLogin", "CustodyIgnoresObservation",
	"StaleObservationOverrides", "WriteThroughLink", "EligibleWithoutFile",
	"AbsentLoginIsChatGpt",
}

func (m cuMutant) String() string { return cuMutantNames[m] }

// cuMv is the Move's phase. The real MovePhase decides whether it is active;
// this copy mirrors Rust's.
type cuMv uint8

const (
	cuMvCapturing cuMv = iota
	cuMvDestinationStarting
	cuMvDestinationOwns
	cuMvCompleted
	cuMvFailed
)

func (m cuMv) real() MovePhase {
	switch m {
	case cuMvCapturing:
		return MovePhaseCapturing
	case cuMvDestinationStarting:
		return MovePhaseDestinationStarting
	case cuMvDestinationOwns:
		return MovePhaseDestinationOwns
	case cuMvCompleted:
		return MovePhaseCompleted
	case cuMvFailed:
		return MovePhaseFailed
	}
	panic("unclassified move phase")
}

type cuLoginKind uint8

const (
	cuLoginAbsent cuLoginKind = iota
	cuLoginCopy
	cuLoginLink
)

// cuLogin is Login: Absent, Copy { owner, rot } or Link { to }. The fields of
// the variants a value is not stay zero, so equal logins are equal values.
type cuLogin struct {
	kind  cuLoginKind
	owner uint8
	rot   uint8
	to    uint8
}

func cuCopyLogin(owner, rot uint8) cuLogin { return cuLogin{kind: cuLoginCopy, owner: owner, rot: rot} }
func cuLinkLogin(to uint8) cuLogin         { return cuLogin{kind: cuLoginLink, to: to} }

type cuHome struct {
	login cuLogin
	// ownership is the profile `ownership.json` names.
	ownership uint8
}

type cuReloadKind uint8

const (
	cuReloadIdle cuReloadKind = iota
	// cuReloadArrived: the restart request landed; the source bridge still
	// runs.
	cuReloadArrived
	// cuReloadReaped: the bridge group has exited.
	cuReloadReaped
	// cuReloadCaptured: the receipt is written (or removed); the write-ahead
	// log is not.
	cuReloadCaptured
	// cuReloadApplying: the log is durable; step k of the replay comes next.
	cuReloadApplying
)

type cuReload struct {
	kind cuReloadKind
	step uint8
}

func cuApplying(step uint8) cuReload { return cuReload{kind: cuReloadApplying, step: step} }

type cuReceipt struct {
	owner uint8
	rot   uint8
	// foreign: not made by a Move of this daemon: no row authorizes it.
	foreign bool
}

type cuCandidate struct {
	dest uint8
	// rot is the destination profile's login as staged.
	rot  uint8
	link bool
}

type cuWorker struct {
	alive bool
	// writer: the harness process that may rewrite the login.
	writer    bool
	wal       bool
	candidate modelOpt[cuCandidate]
	reload    cuReload
	receipts  [cuOps]modelOpt[cuReceipt]
	// held: credential requests are refused: a reload holds the home.
	held bool
}

type cuConn uint8

const (
	cuConnDrain cuConn = iota
	cuConnSync
	cuConnHarvest
	cuConnMove
)

var cuConns = [4]cuConn{cuConnDrain, cuConnSync, cuConnHarvest, cuConnMove}

func (c cuConn) String() string { return [...]string{"Drain", "Sync", "Harvest", "Move"}[c] }

type cuKind uint8

const (
	cuKindReadPage cuKind = iota
	cuKindAck
	cuKindReadCopy
	cuKindInstall
	cuKindHarvestRead
	cuKindRestart
)

// cuGrant is (owner, rot).
type cuGrant struct{ owner, rot uint8 }

// cuItem is (id, receipt).
type cuItem struct {
	id      uint8
	receipt cuReceipt
}

type cuReplyKind uint8

const (
	cuReplyPage cuReplyKind = iota
	cuReplyCopy
	cuReplyDone
	cuReplyRefused
)

// cuReply is Reply: Page { item, more, deferred }, Copy(Option<(u8, u8)>),
// Done or Refused.
type cuReply struct {
	kind     cuReplyKind
	item     modelOpt[cuItem]
	more     bool
	deferred bool
	copy     modelOpt[cuGrant]
}

type cuFlight struct {
	kind  cuKind
	reply cuReply
}

type cuDrainKind uint8

const (
	cuDrainIdle cuDrainKind = iota
	cuDrainReading
	// cuDrainAdopted: the receipt is adopted; the acknowledgement is not sent
	// yet.
	cuDrainAdopted
	cuDrainAcking
)

// cuDrainPh is DrainPh: Idle, Reading, Adopted { id, receipt, more } or
// Acking { id, more }.
type cuDrainPh struct {
	kind    cuDrainKind
	id      uint8
	receipt cuReceipt
	more    bool
}

type cuDrain struct {
	ph        cuDrainPh
	cursor    modelOpt[uint8]
	seen      uint8
	deferred  bool
	rpcFailed bool
}

var cuIdleDrain = cuDrain{}

type cuSyncKind uint8

const (
	cuSyncIdle cuSyncKind = iota
	cuSyncReading
	cuSyncDecide
	cuSyncPushSent
	cuSyncPushReplying
)

// cuSyncPh is SyncPh: Idle, Reading, Decide(Option<(u8, u8)>), PushSent(u8)
// or PushReplying.
type cuSyncPh struct {
	kind cuSyncKind
	copy modelOpt[cuGrant]
	rot  uint8
}

type cuStopKind uint8

const (
	cuStopIdle cuStopKind = iota
	cuStopRequested
	cuStopWriterGone
	cuStopReading
	cuStopRead
	cuStopHarvested
	cuStopFinished
)

// cuStopPh is StopPh: the Read variant carries the copy read.
type cuStopPh struct {
	kind cuStopKind
	copy modelOpt[cuGrant]
}

type cuStop struct {
	path modelOpt[StopPath]
	ph   cuStopPh
}

type cuBudget struct {
	crash, workerCrash, lost, refresh, syncs, stops, moves, drains, busy, picks uint8
}

// Ghost flags: a set bit is a violation and is never cleared.
const (
	cuGWriteThrough uint32 = 1 << iota
	cuGSkippedCopy
	cuGPullAcross
	cuGHarvestAcross
	cuGReceiptEarly
	cuGRowEarly
	cuGUnauthorized
	cuGInstallHeld
	cuGLiveWriter
	cuGNonLoginPull
	cuGLoginlessPick
	cuGRestoreLink
	cuGRestoreDowngrade
	cuGPrunedLive
	cuGKeyStripped
)

// Witness bits: reachability marks.
const (
	cuWDaemonCrash   uint32 = 1 << 0
	cuWWorkerCrash   uint32 = 1 << 1
	cuWCrashDraining uint32 = 1 << 2
	cuWCrashPaging   uint32 = 1 << 3
	cuWCutArrived    uint32 = 1 << 4
	cuWCutReaped     uint32 = 1 << 5
	cuWCutCaptured   uint32 = 1 << 6
	// cuWCutApply is shifted by the step: cuWCutApply << k for Applying(k), k
	// in 0..=5.
	cuWCutApply       uint32 = 1 << 7
	cuWRefreshed      uint32 = 1 << 14
	cuWHarvestAdopts  uint32 = 1 << 15
	cuWStopRemoves    uint32 = 1 << 16
	cuWReceiptAdopted uint32 = 1 << 17
	cuWRowPruned      uint32 = 1 << 18
	cuWPaged          uint32 = 1 << 19
	cuWReloadDone     uint32 = 1 << 20
	cuWPulled         uint32 = 1 << 21
	cuWPushed         uint32 = 1 << 22
	cuWRestored       uint32 = 1 << 23
	cuWLinkReplaced   uint32 = 1 << 24
	cuWPicked         uint32 = 1 << 25
	cuWMoveRefused    uint32 = 1 << 26
	cuWRestaged       uint32 = 1 << 27
	cuWRowCleared     uint32 = 1 << 28
)

type cuState struct {
	exists [2]bool
	pgen   [2]uint8
	// hw is the newest generation ever issued for each profile.
	hw     [2]uint8
	home   modelOpt[cuHome]
	worker cuWorker
	rows   [cuOps]modelOpt[uint8]
	// mv is the Move's real phase.
	mv   modelOpt[cuMv]
	dest uint8
	// sess is the profile the session record names.
	sess    uint8
	drain   cuDrain
	sync    cuSyncPh
	stop    cuStop
	flights [4]modelOpt[cuFlight]
	// observed is what the daemon first saw of the staged login (the probe a
	// remote target is judged by, and StaleObservationOverrides).
	observed modelOpt[cuLogin]
	budget   cuBudget
	ghost    uint32
	witness  uint32
	// lost: bit kind * 2 + refused: a reply of that kind was lost.
	lost uint16
	// excused: a harvest read failed on a path that went on: reported, not
	// silent.
	excused bool
}

type cuActionKind uint8

const (
	cuActRefresh cuActionKind = iota
	cuActDaemonCrash
	cuActWorkerCrash
	cuActWorkerRecover
	cuActDeliver
	cuActLose
	cuActSyncStart
	cuActSyncDecide
	cuActPushArrive
	cuActStopBegin
	cuActStopWorker
	cuActHarvestSend
	cuActHarvestApply
	cuActStopFinish
	cuActMoveBegin
	cuActMoveRestart
	cuActMoveRestartBusy
	cuActMoveFail
	cuActMoveFinish
	cuActReap
	cuActCapture
	cuActWriteWal
	cuActApply
	cuActDrainStart
	cuActDrainAckSend
	cuActPick
)

// cuAction is Action: Deliver and Lose carry a connection, StopBegin a path.
type cuAction struct {
	kind cuActionKind
	conn cuConn
	path StopPath
}

var cuActionNames = [...]string{
	"Refresh", "DaemonCrash", "WorkerCrash", "WorkerRecover", "Deliver", "Lose",
	"SyncStart", "SyncDecide", "PushArrive", "StopBegin", "StopWorker",
	"HarvestSend", "HarvestApply", "StopFinish", "MoveBegin", "MoveRestart",
	"MoveRestartBusy", "MoveFail", "MoveFinish", "Reap", "Capture", "WriteWal",
	"Apply", "DrainStart", "DrainAckSend", "Pick",
}

func (a cuAction) String() string {
	switch a.kind {
	case cuActDeliver, cuActLose:
		return fmt.Sprintf("%s(%v)", cuActionNames[a.kind], a.conn)
	case cuActStopBegin:
		return fmt.Sprintf("StopBegin(%d)", a.path)
	default:
		return cuActionNames[a.kind]
	}
}

// cuWrite says whether a harness that refreshes through a link keeps it.
type cuWrite uint8

const (
	cuWriteResolveThenRename cuWrite = iota
	cuWritePlainRename
)

type cuProvider uint8

const (
	// cuProviderNative: the profile's own login file.
	cuProviderNative cuProvider = iota //nolint:unused // the zero value names the native login
	// cuProviderInlineKey: an inline API key in the harness configuration.
	cuProviderInlineKey
)

// cuTarget is where a session runs, as far as its login's observation goes: a
// local target is read from here, a remote one through its probe.
type cuTarget int

const (
	cuTargetLocalBare cuTarget = iota
	cuTargetOther
)

type custodian struct {
	mutant cuMutant
	kind   HarnessKind
	target cuTarget
	// legacyCandidateLink: the reload candidate a Move staged is one the
	// previous release prepared, whose manifest links the login to the
	// profile's. Nothing stages a link now (#1874).
	legacyCandidateLink bool
	write               cuWrite
	provider            cuProvider
	// harvestEverywhere: the harvest table: production's, or the proposed
	// fix (every path).
	harvestEverywhere bool
	// readsReloadLog: the fix also reads whether a reload log is pending.
	readsReloadLog bool
	paths          []StopPath
	// reload: the worker's reload as separate steps, or as one.
	reload bool
	drain  bool
	sync   bool
	pick   bool
	// unserializedJobs: credential jobs are not serialized with the Move's
	// restart. In production the session actor serializes them: a job holds
	// the connection, and the Move's lease waits for it.
	unserializedJobs bool
	// suppliesKey: a launch with the key the target supplies (G8-3), or
	// without.
	suppliesKey bool
	init        cuState
}

type cuScenario func(cuMutant) custodian

func (m custodian) grantBytes(owner, rot uint8) []byte {
	switch m.kind {
	case HarnessKindCodex:
		return []byte(fmt.Sprintf(
			`{"last_refresh":"2026-12-01T00:00:%02dZ","owner":%d,"tokens":{"refresh_token":"r%d%d"}}`,
			rot, owner, owner, rot))
	case HarnessKindKimi:
		return []byte(fmt.Sprintf(
			`{"expires_at":%d,"access_token":"a%d-%d","refresh_token":"r%d-%d"}`,
			1_800_000_000+int64(rot), owner, rot, owner, rot))
	default:
		panic(fmt.Sprintf("unsupported custody harness %v", m.kind))
	}
}

// cuSnapshots memoises the snapshot of each grant: the model asks for the
// same few at every step.
var cuSnapshots sync.Map

func (m custodian) snapshot(grant modelOpt[cuGrant]) CredentialSnapshot {
	if !grant.ok || grant.v.rot == 0 {
		return CredentialSnapshotAbsent()
	}
	key := struct {
		kind  HarnessKind
		grant cuGrant
	}{m.kind, grant.v}
	if cached, found := cuSnapshots.Load(key); found {
		return cached.(CredentialSnapshot)
	}
	snapshot := CredentialSnapshotOf(m.kind, m.grantBytes(grant.v.owner, grant.v.rot))
	cuSnapshots.Store(key, snapshot)
	return snapshot
}

func cuProfileFile(profile uint8) string {
	return fmt.Sprintf("/profiles/%d/auth.json", profile)
}

func cuObserve(login cuLogin) LinkObservation {
	switch login.kind {
	case cuLoginAbsent:
		return LinkObservationAbsent{}
	case cuLoginCopy:
		return LinkObservationRegular{}
	case cuLoginLink:
		pointsAt := cuProfileFile(login.to)
		return LinkObservationLink{PointsAt: &pointsAt}
	}
	panic("unclassified login")
}

func cuRowAuthorizes(rows *[cuOps]modelOpt[uint8], id, owner uint8, harness HarnessKind) bool {
	var pending []PendingRetiredLogin
	for op, row := range rows {
		if row.ok {
			pending = append(pending, PendingRetiredLogin{
				OperationID:     fmt.Sprintf("op%d", op),
				SourceProfileID: fmt.Sprintf("p%d", row.v),
				HarnessKind:     harness,
				StoreID:         "store",
			})
		}
	}
	return Authorize(&ReceiptIdentity{
		OperationID: fmt.Sprintf("op%d", id),
		ProfileID:   fmt.Sprintf("p%d", owner),
		Harness:     harness,
		StoreID:     "store",
	}, pending) != nil
}

func (m custodian) receiptFingerprint(receipt cuReceipt) string {
	return CredentialFingerprint(m.grantBytes(receipt.owner, receipt.rot))
}

// adoptInto is install_if_newer into a profile's login.
func (m custodian) adoptInto(state *cuState, profile, rot uint8) bool {
	var current modelOpt[cuGrant]
	if state.pgen[profile] > 0 {
		current = modelSome(cuGrant{profile, state.pgen[profile]})
	}
	canonical := m.snapshot(current)
	incoming := m.snapshot(modelSome(cuGrant{profile, rot}))
	if Reconcile(&canonical, &incoming) == SyncActionPull {
		state.pgen[profile] = rot
		return true
	}
	return false
}

func cuCopyOf(home cuHome) modelOpt[cuGrant] {
	if home.login.kind == cuLoginCopy {
		return modelSome(cuGrant{home.login.owner, home.login.rot})
	}
	return modelOpt[cuGrant]{}
}

func cuBaseState() cuState {
	return cuState{
		exists: [2]bool{true, true},
		pgen:   [2]uint8{1, 1},
		hw:     [2]uint8{1, 1},
		home:   modelSome(cuHome{login: cuCopyLogin(cuA, 1), ownership: cuA}),
		worker: cuWorker{alive: true, writer: true},
		dest:   cuB,
		sess:   cuA,
		budget: cuBudget{crash: 1, workerCrash: 1, lost: 1},
	}
}

func cuNew(mutant cuMutant, init cuState, kind HarnessKind, target cuTarget) custodian {
	return custodian{
		mutant: mutant,
		kind:   kind,
		target: target,
		write:  cuWriteResolveThenRename,
		init:   init,
	}
}

// ---- the scenarios -------------------------------------------------------

// cuStopScenario: every stop path over a copy a harness refreshes: the
// harvest, its crashes and lost replies, and the harvest gap.
func cuStopScenario(mutant cuMutant) custodian {
	init := cuBaseState()
	// The profile is ahead of the copy, so a push is possible too.
	init.pgen = [2]uint8{2, 1}
	init.hw = [2]uint8{2, 1}
	init.budget.refresh = 1
	init.budget.syncs = 1
	init.budget.stops = 1
	model := cuNew(mutant, init, HarnessKindKimi, cuTargetOther)
	model.sync = true
	model.paths = nil
	for _, path := range StopPathAll {
		if path != StopPathInPlaceMove {
			model.paths = append(model.paths, path)
		}
	}
	return model
}

// cuStopFixed: the same, with the harvest on every path, as the fix would
// have it.
func cuStopFixed(mutant cuMutant) custodian {
	model := cuStopScenario(mutant)
	model.harvestEverywhere = true
	return model
}

// cuPark: the park alone, as production runs it.
func cuPark(mutant cuMutant) custodian {
	model := cuStopScenario(mutant)
	model.paths = []StopPath{StopPathPark}
	return model
}

// cuParkMixed: the park of a session whose home was staged for the other
// profile.
func cuParkMixed(mutant cuMutant) custodian {
	model := cuPark(mutant)
	model.init.home = modelSome(cuHome{login: cuCopyLogin(cuB, 2), ownership: cuB})
	model.init.hw = [2]uint8{2, 2}
	model.init.pgen = [2]uint8{2, 2}
	model.init.budget.refresh = 0
	model.init.budget.syncs = 0
	model.sync = false
	return model
}

// cuLinkScenario: a link on this machine, a harness that renames over it, and
// a close.
func cuLinkScenario(mutant cuMutant) custodian {
	init := cuBaseState()
	init.home = modelSome(cuHome{login: cuLinkLogin(cuA), ownership: cuA})
	init.budget.refresh = 1
	init.budget.syncs = 2
	init.budget.stops = 1
	model := cuNew(mutant, init, HarnessKindCodex, cuTargetLocalBare)
	model.sync = true
	model.paths = []StopPath{StopPathClose}
	model.write = cuWritePlainRename
	model.harvestEverywhere = true
	return model
}

// cuLinkStale: a remote session whose link its probe still reports as a copy:
// the worker's own refusal is what stops a write through it.
func cuLinkStale(mutant cuMutant) custodian {
	model := cuLinkResolving(mutant)
	model.init.pgen = [2]uint8{2, 1}
	model.init.hw = [2]uint8{2, 1}
	model.init.observed = modelSome(cuCopyLogin(cuA, 1))
	model.init.budget.refresh = 0
	model.init.budget.stops = 0
	model.target = cuTargetOther
	model.paths = nil
	return model
}

// cuLinkResolving: the same, for a harness that resolves the link before it
// renames.
func cuLinkResolving(mutant cuMutant) custodian {
	model := cuLinkScenario(mutant)
	model.write = cuWriteResolveThenRename
	return model
}

// cuScheme: sync of a session whose profile signs in some other way: it never
// pulls a login.
func cuScheme(mutant cuMutant) custodian {
	init := cuBaseState()
	init.home = modelSome(cuHome{login: cuCopyLogin(cuA, 2), ownership: cuA})
	init.hw = [2]uint8{2, 1}
	init.budget.syncs = 1
	model := cuNew(mutant, init, HarnessKindCodex, cuTargetOther)
	model.sync = true
	model.provider = cuProviderInlineKey
	return model
}

// cuReloadSwitch: an in-place Move to another profile: the worker's reload
// with every log cut, the fence, a sync pass beside it, and a drain.
func cuReloadSwitch(mutant cuMutant) custodian {
	init := cuBaseState()
	init.pgen = [2]uint8{1, 2}
	init.hw = [2]uint8{3, 2}
	init.home = modelSome(cuHome{login: cuCopyLogin(cuA, 3), ownership: cuA})
	init.budget.moves = 1
	init.budget.drains = 1
	init.budget.syncs = 1
	model := cuNew(mutant, init, HarnessKindKimi, cuTargetOther)
	model.reload = true
	model.drain = true
	model.sync = true
	return model
}

// cuReloadBusy: the same Move when the worker may refuse the restart.
func cuReloadBusy(mutant cuMutant) custodian {
	model := cuReloadSwitch(mutant)
	model.init.budget.busy = 1
	return model
}

// cuReloadLink: the same Move for a session whose login is a link an earlier
// release made on this machine, with the candidate that release prepared.
func cuReloadLink(mutant cuMutant) custodian {
	model := cuReloadSwitch(mutant)
	model.kind = HarnessKindCodex
	model.target = cuTargetLocalBare
	model.legacyCandidateLink = true
	model.init.home = modelSome(cuHome{login: cuLinkLogin(cuA), ownership: cuA})
	model.init.hw = [2]uint8{1, 2}
	model.init.pgen = [2]uint8{1, 2}
	return model
}

// cuReloadSame: a reload that keeps the profile: the retired grant is
// restored.
func cuReloadSame(mutant cuMutant) custodian {
	model := cuReloadSwitch(mutant)
	model.init.dest = cuA
	model.init.pgen = [2]uint8{3, 2}
	model.init.hw = [2]uint8{4, 2}
	model.init.home = modelSome(cuHome{login: cuCopyLogin(cuA, 4), ownership: cuA})
	model.init.budget.syncs = 0
	return model
}

// cuReloadSameStale: a reload to the same profile where the staged
// destination is already newer than the retired grant.
func cuReloadSameStale(mutant cuMutant) custodian {
	model := cuReloadSame(mutant)
	model.init.pgen = [2]uint8{5, 2}
	model.init.hw = [2]uint8{5, 2}
	return model
}

// cuReloadLinkSame: a reload to the same profile, from a copy, with the
// candidate an earlier release prepared for a harness that linked on this
// machine.
func cuReloadLinkSame(mutant cuMutant) custodian {
	model := cuReloadSame(mutant)
	model.kind = HarnessKindCodex
	model.target = cuTargetLocalBare
	model.legacyCandidateLink = true
	model.init.budget.syncs = 0
	return model
}

// cuUnserialized: credential jobs that nothing serializes with the Move's
// restart, with a receipt from an earlier Move and a refresh after an aborted
// reload.
func cuUnserialized(mutant cuMutant) custodian {
	model := cuReloadSwitch(mutant)
	model.unserializedJobs = true
	model.init.budget.drains = 1
	model.init.budget.syncs = 0
	model.init.budget.refresh = 1
	model.init.worker.receipts[0] = modelSome(cuReceipt{owner: cuA, rot: 2})
	model.init.rows[0] = modelSome(cuA)
	return model
}

// cuUnserializedPushing: the same, where a stale credential install can
// arrive late.
func cuUnserializedPushing(mutant cuMutant) custodian {
	model := cuUnserialized(mutant)
	model.init.pgen = [2]uint8{4, 2}
	model.init.hw = [2]uint8{4, 2}
	model.init.home = modelSome(cuHome{login: cuCopyLogin(cuA, 2), ownership: cuA})
	model.init.worker.receipts[0] = modelOpt[cuReceipt]{}
	model.init.rows[0] = modelOpt[uint8]{}
	model.init.budget.drains = 0
	model.init.budget.refresh = 0
	model.init.budget.syncs = 1
	model.sync = true
	return model
}

// cuStopDuringReload: a close that reaches a worker a crash left half way
// through a reload.
func cuStopDuringReload(mutant cuMutant) custodian {
	model := cuReloadSwitch(mutant)
	model.init.budget.drains = 0
	model.init.budget.syncs = 0
	model.init.budget.stops = 1
	model.paths = []StopPath{StopPathClose}
	model.harvestEverywhere = true
	model.drain = false
	model.sync = false
	return model
}

// cuStopDuringReloadGuarded: the same, with the fix reading the reload log.
func cuStopDuringReloadGuarded(mutant cuMutant) custodian {
	model := cuStopDuringReload(mutant)
	model.readsReloadLog = true
	return model
}

// cuDrainScenario: the daemon's drain: paging, acknowledgement, pruning and
// authority, with the worker's side of the Move reduced to one step.
func cuDrainScenario(mutant cuMutant) custodian {
	init := cuBaseState()
	init.hw = [2]uint8{4, 1}
	init.pgen = [2]uint8{1, 1}
	init.home = modelSome(cuHome{login: cuCopyLogin(cuA, 4), ownership: cuA})
	// An earlier Move's receipt and row, and a receipt no row authorizes.
	init.worker.receipts[0] = modelSome(cuReceipt{owner: cuA, rot: 3})
	init.rows[0] = modelSome(cuA)
	init.worker.receipts[1] = modelSome(cuReceipt{owner: cuB, rot: 5, foreign: true})
	init.budget.drains = 2
	init.budget.moves = 1
	model := cuNew(mutant, init, HarnessKindKimi, cuTargetOther)
	model.drain = true
	return model
}

// cuEligibility: choosing a profile with no login file for a launch.
func cuEligibility(mutant cuMutant) custodian {
	init := cuBaseState()
	init.home = modelOpt[cuHome]{}
	init.budget.picks = 1
	model := cuNew(mutant, init, HarnessKindCodex, cuTargetOther)
	model.pick = true
	return model
}

// cuEligibilityWithKey: the same when the target supplies a key.
func cuEligibilityWithKey(mutant cuMutant) custodian {
	model := cuEligibility(mutant)
	model.suppliesKey = true
	return model
}

// ---- helpers ---------------------------------------------------------------

func cuSet(bits *uint32, bit uint32) { *bits |= bit }

func (m custodian) canRequest(state *cuState, conn cuConn) bool {
	return !state.flights[conn].ok
}

func (m custodian) fenced(state *cuState) bool {
	return state.mv.ok && (state.mv.v == cuMvDestinationStarting || state.mv.v == cuMvDestinationOwns)
}

// schemeNow is the profile's scheme as production classifies it (the mutant
// misclassifies an inline key).
func (m custodian) schemeNow() LoginScheme {
	if m.provider == cuProviderInlineKey && m.mutant == cuMutantInlineKeyIsNativeLogin {
		return LoginSchemeNativeFile
	}
	return m.trueScheme()
}

// trueScheme is what the profile's authentication really is.
func (m custodian) trueScheme() LoginScheme {
	switch {
	case m.provider == cuProviderInlineKey:
		return LoginSchemeNoFile
	case m.kind.KeepsLoginsInDatabase():
		return LoginSchemeNativeStore
	}
	return LoginSchemeNativeFile
}

// custody is the custody the daemon acts on: one function, fed the daemon's
// view.
func (m custodian) custody(state *cuState) Custody {
	if !state.home.ok {
		return CustodyNotALogin
	}
	home := state.home.v
	scheme := m.schemeNow()
	if m.mutant == cuMutantSkipFromSecondSource {
		// The second source still says the profile has a native login.
		scheme = LoginSchemeNativeFile
	}
	owning := cuProfileFile(state.sess)
	// One observation per target: a local target is read now, and what the
	// daemon saw earlier never overrides it; a remote target cannot be read
	// from here, so its probe's answer is the observation.
	fresh := cuObserve(home.login)
	probedLogin := home.login
	if state.observed.ok {
		probedLogin = state.observed.v
	}
	probed := cuObserve(probedLogin)
	var observation LinkObservation
	switch m.mutant {
	case cuMutantCustodyIgnoresObservation:
		// Whatever the file is, it is taken for the link an earlier release made.
		observation = LinkObservationLink{PointsAt: nil}
	case cuMutantStaleObservationOverrides:
		if _, isLink := probed.(LinkObservationLink); isLink {
			observation = probed
		} else {
			observation = fresh
		}
	default:
		switch m.target {
		case cuTargetLocalBare:
			observation = fresh
		case cuTargetOther:
			observation = probed
		}
	}
	return LoginCustody(m.kind, scheme, observation, owning)
}

// trueCustody is what the home really is, whatever the daemon believes.
func (m custodian) trueCustody(state *cuState) Custody {
	if !state.home.ok {
		return CustodyNotALogin
	}
	return LoginCustody(
		m.kind, m.trueScheme(),
		cuObserve(state.home.v.login), cuProfileFile(state.sess))
}

func (m custodian) callsHarvest(path StopPath) bool {
	if m.mutant == cuMutantParkSkipsHarvest && path == StopPathPark {
		return false
	}
	return m.harvestEverywhere || path.CallsHarvest()
}

// The Move hold is already active when the restart arrives, before the
// worker captures the receipt and writes the reload WAL.
func (w *cuWorker) retiredLoginsDeferred() bool {
	return w.held || w.wal
}

// page is the worker's answer to a page request.
func (m custodian) page(state *cuState, cursor modelOpt[uint8]) cuReply {
	if state.worker.retiredLoginsDeferred() {
		return cuReply{kind: cuReplyPage, deferred: true}
	}
	var first modelOpt[cuItem]
	more := false
	for id, receipt := range state.worker.receipts {
		if !receipt.ok || (cursor.ok && uint8(id) <= cursor.v) {
			continue
		}
		if !first.ok {
			first = modelSome(cuItem{uint8(id), receipt.v})
		} else {
			more = true
			break
		}
	}
	return cuReply{kind: cuReplyPage, item: first, more: more}
}

func cuLoseBit(kind cuKind, reply cuReply) uint16 {
	refused := uint16(0)
	if reply.kind == cuReplyRefused {
		refused = 1
	}
	return 1 << (uint16(kind)*2 + refused)
}

// ackEffect is the worker's side of an acknowledgement, decided on arrival.
func (m custodian) ackEffect(s *cuState, id uint8, listed cuReceipt) cuReply {
	held := s.worker.receipts[id]
	var heldView Held = HeldNothing{}
	if held.ok {
		heldView = HeldLogin{Fingerprint: m.receiptFingerprint(held.v)}
	}
	expected := m.receiptFingerprint(listed)
	plan := AckPlanOf(s.worker.retiredLoginsDeferred(), heldView, expected)
	if plan == AckRefuseChanged && m.mutant == cuMutantAckUnconditional {
		plan = AckDelete
	}
	switch plan {
	case AckRefuseReloadCommitting, AckRefuseChanged:
		return cuReply{kind: cuReplyRefused}
	case AckAlreadyGone:
		return cuReply{kind: cuReplyDone}
	case AckDelete:
		if held.ok && s.exists[held.v.owner] && s.pgen[held.v.owner] < held.v.rot {
			cuSet(&s.ghost, cuGReceiptEarly)
		}
		s.worker.receipts[id] = modelOpt[cuReceipt]{}
		return cuReply{kind: cuReplyDone}
	}
	panic("unclassified ack plan")
}

// clearRow: the daemon clears a row; the receipt it authorizes must be gone.
func (m custodian) clearRow(s *cuState, id uint8, ghost uint32) {
	if r := s.worker.receipts[id]; r.ok && !r.v.foreign {
		cuSet(&s.ghost, ghost)
	}
	s.rows[id] = modelOpt[uint8]{}
}

// drainContinue is what the daemon does next in a drain after one receipt is
// settled.
func (m custodian) drainContinue(s *cuState, more bool) {
	switch {
	case more && !s.worker.alive:
		// The next page cannot be read: the drain ends with an error.
		s.drain = cuIdleDrain
	case more:
		s.drain.ph = cuDrainPh{kind: cuDrainReading}
		s.flights[cuConnDrain] = modelSome(cuFlight{kind: cuKindReadPage, reply: m.page(s, s.drain.cursor)})
	default:
		m.drainFinish(s)
	}
}

func (m custodian) drainFinish(s *cuState) {
	var proves bool
	switch m.mutant {
	case cuMutantPruneOnDeferredScan:
		proves = !s.drain.rpcFailed
	case cuMutantPruneAfterRpcFailure:
		proves = !s.drain.deferred
	default:
		proves = ScanEnd{Deferred: s.drain.deferred, RpcFailed: s.drain.rpcFailed}.ProvesAbsence()
	}
	if proves {
		for op := 0; op < cuOps; op++ {
			id := uint8(op)
			if !s.rows[op].ok || s.drain.seen&(1<<id) != 0 {
				continue
			}
			moveActive := id == cuMoveID && s.mv.ok && s.mv.v.real().IsActive()
			if moveActive && m.mutant != cuMutantPruneIgnoresMoveActive {
				continue
			}
			m.clearRow(s, id, cuGPrunedLive)
			cuSet(&s.witness, cuWRowPruned)
		}
	}
	s.drain = cuIdleDrain
}

// fail: a reply that cannot reach the daemon: the caller sees an error.
func (m custodian) fail(s *cuState, conn cuConn) {
	switch conn {
	case cuConnDrain:
		switch s.drain.ph.kind {
		case cuDrainReading:
			s.drain = cuIdleDrain
		case cuDrainAcking:
			s.drain.rpcFailed = true
			m.drainContinue(s, s.drain.ph.more)
		case cuDrainIdle, cuDrainAdopted:
		}
	case cuConnSync:
		s.sync = cuSyncPh{}
	case cuConnHarvest:
		if s.stop.ph.kind == cuStopReading {
			// The read failed: the path goes on, and says so.
			s.excused = true
			s.stop.ph = cuStopPh{kind: cuStopHarvested}
		}
	case cuConnMove:
	}
}

func (m custodian) deliver(s *cuState, conn cuConn, flight cuFlight) {
	reply := flight.reply
	switch {
	case conn == cuConnDrain && reply.kind == cuReplyPage:
		if m.mutant != cuMutantPruneOnDeferredScan {
			s.drain.deferred = s.drain.deferred || reply.deferred
		}
		more := reply.more && m.mutant != cuMutantSinglePageScan
		var last, cursor *string
		if reply.item.ok {
			text := fmt.Sprintf("op%d", reply.item.v.id)
			last = &text
		}
		if s.drain.cursor.ok {
			text := fmt.Sprintf("op%d", s.drain.cursor.v)
			cursor = &text
		}
		if !PageAdvances(cursor, last, more) {
			s.drain = cuIdleDrain
			return
		}
		if !reply.item.ok {
			m.drainFinish(s)
			return
		}
		id, receipt := reply.item.v.id, reply.item.v.receipt
		s.drain.cursor = modelSome(id)
		s.drain.seen |= 1 << id
		authorized := m.mutant == cuMutantAuthorizeByWorkerIdentity ||
			cuRowAuthorizes(&s.rows, id, receipt.owner, m.kind)
		source := SourceProfileMissing
		if s.exists[receipt.owner] {
			source = SourceProfilePresent
		}
		plan := ReceiptPlanOf(authorized, source)
		if plan == ReceiptPlanAdopt && !cuRowAuthorizes(&s.rows, id, receipt.owner, m.kind) {
			cuSet(&s.ghost, cuGUnauthorized)
		}
		switch plan {
		case ReceiptPlanRefuse, ReceiptPlanRetain:
			m.drainContinue(s, more)
		case ReceiptPlanAdopt, ReceiptPlanDiscardWithoutAdopting:
			if plan == ReceiptPlanAdopt && m.adoptInto(s, receipt.owner, receipt.rot) {
				cuSet(&s.witness, cuWReceiptAdopted)
			}
			if m.mutant == cuMutantClearRowBeforeAck {
				m.clearRow(s, id, cuGRowEarly)
			}
			s.drain.ph = cuDrainPh{kind: cuDrainAdopted, id: id, receipt: receipt, more: more}
		}
	case conn == cuConnDrain && reply.kind == cuReplyDone:
		if s.drain.ph.kind != cuDrainAcking {
			return
		}
		id, more := s.drain.ph.id, s.drain.ph.more
		if s.rows[id].ok {
			cuSet(&s.witness, cuWRowCleared)
			m.clearRow(s, id, cuGRowEarly)
		}
		m.drainContinue(s, more)
	case conn == cuConnDrain && reply.kind == cuReplyRefused:
		if s.drain.ph.kind != cuDrainAcking {
			return
		}
		s.drain.rpcFailed = true
		m.drainContinue(s, s.drain.ph.more)
	case conn == cuConnDrain:
		// Reply::Copy
	case conn == cuConnSync && reply.kind == cuReplyCopy:
		s.sync = cuSyncPh{kind: cuSyncDecide, copy: reply.copy}
	case conn == cuConnSync:
		s.sync = cuSyncPh{}
	case conn == cuConnHarvest && reply.kind == cuReplyCopy:
		s.stop.ph = cuStopPh{kind: cuStopRead, copy: reply.copy}
	case conn == cuConnHarvest:
		m.fail(s, cuConnHarvest)
	case conn == cuConnMove && reply.kind == cuReplyDone:
		if s.mv.ok && s.mv.v == cuMvDestinationStarting {
			s.mv = modelSome(cuMvDestinationOwns)
		}
	default:
		cuSet(&s.witness, cuWMoveRefused)
		s.mv = modelSome(cuMvFailed)
	}
}

// harvest is HarvestDecision on a copy read from the home.
func (m custodian) harvest(s *cuState, copy modelOpt[cuGrant], writerGone bool) Harvest {
	if !s.home.ok {
		return HarvestSkip{Reason: SkipReasonNoStagedHome{}}
	}
	home := s.home.v
	custody := m.custody(s)
	expected := fmt.Sprintf("p%d", s.sess)
	owner := fmt.Sprintf("p%d", home.ownership)
	facts := HarvestFacts{
		Kind:                m.kind,
		Custody:             custody,
		StagedHomeOwned:     true,
		ExpectedProfile:     expected,
		Profile:             ProfileStateMissing,
		WriterGone:          writerGone,
		ReloadCommitPending: m.readsReloadLog && s.worker.wal,
		Copy:                CopyReadingAbsent{},
	}
	if m.mutant != cuMutantHarvestIgnoresOwnership {
		facts.OwnershipProfile = &owner
	}
	if s.exists[s.sess] {
		facts.Profile = ProfileStatePresent
	}
	if copy.ok {
		facts.Copy = CopyReadingPresent{Harvestable: true}
	}
	return HarvestDecision(&facts)
}

// finishStop is the destructive end of a stop path: the home goes, or is
// staged again.
func (m custodian) finishStop(s *cuState) {
	if !s.stop.path.ok {
		return
	}
	switch s.stop.path.v {
	case StopPathClose, StopPathSuspend, StopPathDestroy, StopPathHostDestroy:
		cuSet(&s.witness, cuWStopRemoves)
		s.home = modelOpt[cuHome]{}
		s.worker.alive = false
		s.worker.writer = false
	case StopPathPark, StopPathWorkerReplacement, StopPathInPlaceMove:
		cuSet(&s.witness, cuWRestaged)
		// Staging writes a copy over whatever the home held, a link an earlier
		// release made included.
		s.home = modelSome(cuHome{login: cuCopyLogin(s.sess, s.pgen[s.sess]), ownership: s.sess})
		s.worker.alive = true
		s.worker.writer = true
	}
	s.stop.ph = cuStopPh{kind: cuStopFinished}
}

// capture is `capture_retired_login`: the worker reads the source home.
func (m custodian) capture(s *cuState) {
	if !s.home.ok {
		s.worker.receipts[cuMoveID] = modelOpt[cuReceipt]{}
		return
	}
	home := s.home.v
	if s.worker.writer {
		cuSet(&s.ghost, cuGLiveWriter)
	}
	copy := cuCopyOf(home)
	owner := fmt.Sprintf("p%d", home.ownership)
	facts := HarvestFacts{
		Kind:             m.kind,
		Custody:          CustodyCopy,
		StagedHomeOwned:  true,
		OwnershipProfile: &owner,
		ExpectedProfile:  owner,
		Profile:          ProfileStatePresent,
		WriterGone:       true,
		Copy:             CopyReadingAbsent{},
	}
	if copy.ok {
		facts.Copy = CopyReadingPresent{Harvestable: true}
	}
	decision := HarvestDecision(&facts)
	skipByMutant := m.mutant == cuMutantCaptureOnlyCodex && m.kind != HarnessKindCodex
	s.worker.receipts[cuMoveID] = modelOpt[cuReceipt]{}
	if _, adopt := decision.(HarvestAdopt); adopt && copy.ok && !skipByMutant {
		if copy.v.owner != home.ownership {
			cuSet(&s.ghost, cuGHarvestAcross)
		}
		s.worker.receipts[cuMoveID] = modelSome(cuReceipt{owner: home.ownership, rot: copy.v.rot})
	}
}

// restore is `reconcile_retired_login`.
func (m custodian) restore(s *cuState) {
	if !s.worker.candidate.ok || !s.home.ok {
		return
	}
	candidate, home := s.worker.candidate.v, s.home.v
	receipt := s.worker.receipts[cuMoveID]
	var destination Destination
	switch home.login.kind {
	case cuLoginAbsent:
		destination = DestinationAbsent{}
	case cuLoginLink:
		destination = DestinationLink{}
	case cuLoginCopy:
		destination = DestinationRegular{Bytes: m.grantBytes(home.login.owner, home.login.rot)}
	}
	facts := RestoreFacts{
		SharesProfileLogin:    candidate.link,
		SameProfileAndHarness: receipt.ok && receipt.v.owner == candidate.dest,
		Destination:           destination,
		Kind:                  m.kind,
	}
	if receipt.ok {
		facts.Receipt = m.grantBytes(receipt.v.owner, receipt.v.rot)
		facts.HasReceipt = true
	}
	same := facts.SameProfileAndHarness
	plan := RestorePlanOf(&facts)
	_, writes := plan.(RestoreWrite)
	if same && !writes {
		if keep, isKeep := plan.(RestoreKeep); m.mutant == cuMutantRestoreOverNewer &&
			isKeep && keep.Reason == KeepReasonDestinationIsNewer {
			writes = true
		}
		if m.mutant == cuMutantRestoreFollowsLink && home.login.kind == cuLoginLink {
			writes = true
		}
	}
	if !writes || !receipt.ok {
		return
	}
	r := receipt.v
	switch home.login.kind {
	case cuLoginLink:
		cuSet(&s.ghost, cuGRestoreLink)
		s.pgen[home.login.to] = r.rot
	case cuLoginCopy:
		if home.login.owner == r.owner && r.rot < home.login.rot {
			cuSet(&s.ghost, cuGRestoreDowngrade)
		}
		cuSet(&s.witness, cuWRestored)
		home.login = cuCopyLogin(r.owner, r.rot)
		s.home = modelSome(home)
	case cuLoginAbsent:
		cuSet(&s.witness, cuWRestored)
		home.login = cuCopyLogin(r.owner, r.rot)
		s.home = modelSome(home)
	}
}

// apply is one step of `apply_committed_reload`.
func (m custodian) apply(s *cuState, step uint8) {
	if !s.home.ok {
		return
	}
	home := s.home.v
	candidate := s.worker.candidate
	switch step {
	case 0:
		home.login = cuLogin{}
		s.home = modelSome(home)
	case 1:
		if candidate.ok {
			home.login = cuCopyLogin(candidate.v.dest, candidate.v.rot)
			s.home = modelSome(home)
		}
		if m.mutant == cuMutantCaptureAfterOverlay {
			m.capture(s)
		}
	case 2:
		if candidate.ok && candidate.v.link {
			home.login = cuLinkLogin(candidate.v.dest)
			s.home = modelSome(home)
		}
	case 3:
		m.restore(s)
	case 4:
		if candidate.ok && s.home.ok {
			h := s.home.v
			h.ownership = candidate.v.dest
			s.home = modelSome(h)
		}
	default:
		s.worker.wal = false
		s.worker.reload = cuReload{}
		s.worker.writer = true
		s.worker.held = false
		s.worker.candidate = modelOpt[cuCandidate]{}
		cuSet(&s.witness, cuWReloadDone)
		return
	}
	s.worker.reload = cuApplying(step + 1)
}

// ---- the transition relation -------------------------------------------------

func (m custodian) InitStates() []cuState {
	b := m.init.budget
	if !(b.crash > 0 && b.workerCrash > 0 && b.lost > 0) {
		panic("a scenario may not disable a fault: daemon crash, worker crash or lost reply")
	}
	return []cuState{m.init}
}

func (m custodian) Actions(s cuState) []cuAction {
	var out []cuAction
	w := &s.worker
	stopping := s.stop.ph.kind != cuStopIdle && s.stop.ph.kind != cuStopFinished
	if s.budget.crash > 0 {
		out = append(out, cuAction{kind: cuActDaemonCrash})
	}
	if s.budget.workerCrash > 0 && w.alive && !stopping {
		out = append(out, cuAction{kind: cuActWorkerCrash})
	}
	if !w.alive && s.home.ok && !stopping {
		out = append(out, cuAction{kind: cuActWorkerRecover})
	}
	for _, conn := range cuConns {
		if s.flights[conn].ok {
			out = append(out, cuAction{kind: cuActDeliver, conn: conn})
			if s.budget.lost > 0 {
				out = append(out, cuAction{kind: cuActLose, conn: conn})
			}
		}
	}
	if s.budget.refresh > 0 && w.alive && w.writer && !w.held &&
		s.home.ok && s.home.v.login.kind != cuLoginAbsent {
		out = append(out, cuAction{kind: cuActRefresh})
	}
	if m.sync {
		if s.sync.kind == cuSyncIdle &&
			s.budget.syncs > 0 &&
			w.alive &&
			s.home.ok &&
			s.stop.ph.kind == cuStopIdle &&
			(m.mutant == cuMutantSyncIgnoresFence || (!m.fenced(&s) && m.canRequest(&s, cuConnMove))) &&
			m.canRequest(&s, cuConnSync) {
			out = append(out, cuAction{kind: cuActSyncStart})
		}
		if s.sync.kind == cuSyncDecide {
			out = append(out, cuAction{kind: cuActSyncDecide})
		}
		if s.sync.kind == cuSyncPushSent && w.alive {
			out = append(out, cuAction{kind: cuActPushArrive})
		}
	}
	if s.stop.ph.kind == cuStopIdle && s.budget.stops > 0 && s.home.ok && s.sync.kind == cuSyncIdle {
		for _, path := range m.paths {
			out = append(out, cuAction{kind: cuActStopBegin, path: path})
		}
	}
	if s.stop.path.ok {
		path := s.stop.path.v
		switch s.stop.ph.kind {
		case cuStopRequested:
			out = append(out, cuAction{kind: cuActStopWorker})
		case cuStopWriterGone:
			if m.callsHarvest(path) {
				if m.canRequest(&s, cuConnHarvest) {
					out = append(out, cuAction{kind: cuActHarvestSend})
				}
			} else {
				out = append(out, cuAction{kind: cuActStopFinish})
			}
		case cuStopRead:
			out = append(out, cuAction{kind: cuActHarvestApply})
		case cuStopHarvested:
			out = append(out, cuAction{kind: cuActStopFinish})
		case cuStopIdle, cuStopReading, cuStopFinished:
		}
	}
	if m.reload || m.drain {
		if !s.mv.ok && s.budget.moves > 0 && s.stop.ph.kind == cuStopIdle {
			out = append(out, cuAction{kind: cuActMoveBegin})
		}
		if s.mv.ok && (s.mv.v == cuMvCapturing || s.mv.v == cuMvDestinationStarting) &&
			w.alive &&
			m.canRequest(&s, cuConnMove) &&
			w.reload.kind == cuReloadIdle &&
			!w.wal &&
			w.candidate.ok &&
			(m.unserializedJobs || (s.drain.ph.kind == cuDrainIdle && s.sync.kind == cuSyncIdle)) {
			out = append(out, cuAction{kind: cuActMoveRestart})
			if s.budget.busy > 0 {
				out = append(out, cuAction{kind: cuActMoveRestartBusy})
			}
		}
		if s.mv.ok && s.mv.v == cuMvDestinationStarting &&
			w.alive &&
			m.canRequest(&s, cuConnMove) &&
			(w.wal || w.reload.kind == cuReloadApplying || !w.candidate.ok) {
			// The daemon asks again after a lost reply.
			out = append(out, cuAction{kind: cuActMoveRestart})
		}
		if s.mv.ok && (s.mv.v == cuMvCapturing || s.mv.v == cuMvDestinationStarting) &&
			w.reload.kind == cuReloadIdle &&
			!w.wal &&
			w.candidate.ok &&
			!s.flights[cuConnMove].ok {
			out = append(out, cuAction{kind: cuActMoveFail})
		}
		if s.mv.ok && s.mv.v == cuMvDestinationOwns &&
			w.reload.kind == cuReloadIdle &&
			!w.wal &&
			s.home.ok && s.home.v.ownership == s.dest {
			out = append(out, cuAction{kind: cuActMoveFinish})
		}
	}
	if m.reload && w.alive {
		switch w.reload.kind {
		case cuReloadArrived:
			out = append(out, cuAction{kind: cuActReap})
		case cuReloadReaped:
			out = append(out, cuAction{kind: cuActCapture})
		case cuReloadCaptured:
			out = append(out, cuAction{kind: cuActWriteWal})
		case cuReloadApplying:
			out = append(out, cuAction{kind: cuActApply})
		case cuReloadIdle:
		}
		if m.mutant == cuMutantCaptureBeforeReap && w.reload.kind == cuReloadArrived {
			out = append(out, cuAction{kind: cuActCapture})
		}
	}
	if m.drain &&
		s.drain.ph.kind == cuDrainIdle &&
		s.budget.drains > 0 &&
		cuAnyRow(&s.rows) &&
		w.alive &&
		m.canRequest(&s, cuConnDrain) &&
		(m.unserializedJobs || (!m.fenced(&s) && m.canRequest(&s, cuConnMove))) {
		out = append(out, cuAction{kind: cuActDrainStart})
	}
	if s.drain.ph.kind == cuDrainAdopted && w.alive && m.canRequest(&s, cuConnDrain) {
		out = append(out, cuAction{kind: cuActDrainAckSend})
	}
	if m.pick && s.budget.picks > 0 {
		out = append(out, cuAction{kind: cuActPick})
	}
	return out
}

func cuAnyRow(rows *[cuOps]modelOpt[uint8]) bool {
	for _, row := range rows {
		if row.ok {
			return true
		}
	}
	return false
}

func (m custodian) NextState(last cuState, action cuAction) (cuState, bool) {
	s := last
	switch action.kind {
	case cuActDaemonCrash:
		s.budget.crash--
		cuSet(&s.witness, cuWDaemonCrash)
		if s.drain.ph.kind != cuDrainIdle {
			cuSet(&s.witness, cuWCrashDraining)
			if s.drain.cursor.ok {
				cuSet(&s.witness, cuWCrashPaging)
			}
		}
		// Volatile state goes; the durable intent stays, and its progress
		// starts again.
		s.drain = cuIdleDrain
		s.sync = cuSyncPh{}
		s.flights = [4]modelOpt[cuFlight]{}
		s.observed = modelOpt[cuLogin]{}
		if s.stop.ph.kind != cuStopIdle && s.stop.ph.kind != cuStopFinished {
			s.stop.ph = cuStopPh{kind: cuStopRequested}
		}
	case cuActWorkerCrash:
		s.budget.workerCrash--
		cuSet(&s.witness, cuWWorkerCrash)
		switch last.worker.reload.kind {
		case cuReloadIdle:
		case cuReloadArrived:
			cuSet(&s.witness, cuWCutArrived)
		case cuReloadReaped:
			cuSet(&s.witness, cuWCutReaped)
		case cuReloadCaptured:
			cuSet(&s.witness, cuWCutCaptured)
		case cuReloadApplying:
			cuSet(&s.witness, cuWCutApply<<last.worker.reload.step)
		}
		s.worker.alive = false
		s.worker.writer = false
		s.worker.held = false
		// Replies the worker would send, and requests it would act on, are
		// gone: each caller sees an error.
		for _, conn := range [3]cuConn{cuConnDrain, cuConnSync, cuConnMove} {
			if s.flights[conn].ok {
				s.flights[conn] = modelOpt[cuFlight]{}
				m.fail(&s, conn)
			}
		}
		if s.drain.ph.kind == cuDrainReading {
			m.fail(&s, cuConnDrain)
		}
		if s.drain.ph.kind == cuDrainAdopted {
			more := s.drain.ph.more
			s.drain.rpcFailed = true
			m.drainContinue(&s, more)
		}
		if s.sync.kind == cuSyncPushSent || s.sync.kind == cuSyncReading {
			s.sync = cuSyncPh{}
		}
	case cuActWorkerRecover:
		s.worker.alive = true
		if s.worker.wal {
			s.worker.reload = cuApplying(0)
			s.worker.held = true
			if m.mutant == cuMutantRecaptureOnRollForward {
				s.worker.writer = false
				m.capture(&s)
			}
		} else {
			// No log: the reload never committed, and the old harness starts
			// again over the old files.
			s.worker.reload = cuReload{}
			s.worker.held = false
			s.worker.writer = true
		}
	case cuActDeliver:
		flight := s.flights[action.conn]
		if !flight.ok {
			return last, false
		}
		s.flights[action.conn] = modelOpt[cuFlight]{}
		m.deliver(&s, action.conn, flight.v)
	case cuActLose:
		s.budget.lost--
		flight := s.flights[action.conn]
		if !flight.ok {
			return last, false
		}
		s.flights[action.conn] = modelOpt[cuFlight]{}
		s.lost |= cuLoseBit(flight.v.kind, flight.v.reply)
		m.fail(&s, action.conn)
	case cuActRefresh:
		s.budget.refresh--
		cuSet(&s.witness, cuWRefreshed)
		if !s.home.ok {
			return last, false
		}
		home := s.home.v
		switch home.login.kind {
		case cuLoginCopy:
			owner := home.login.owner
			rot := s.hw[owner] + 1
			s.hw[owner] = rot
			home.login = cuCopyLogin(owner, rot)
			s.home = modelSome(home)
		case cuLoginLink:
			to := home.login.to
			rot := s.hw[to] + 1
			s.hw[to] = rot
			switch m.write {
			case cuWriteResolveThenRename:
				s.pgen[to] = rot
			case cuWritePlainRename:
				cuSet(&s.witness, cuWLinkReplaced)
				home.login = cuCopyLogin(to, rot)
				s.home = modelSome(home)
			}
		case cuLoginAbsent:
			return last, false
		}
	case cuActSyncStart:
		s.budget.syncs--
		if !s.home.ok {
			return last, false
		}
		home := s.home.v
		if !s.observed.ok {
			s.observed = modelSome(home.login)
		}
		custody := m.custody(&s)
		if custody.SkipsLoginFileSync() && m.trueCustody(&s).HoldsPullableCopy() {
			cuSet(&s.ghost, cuGSkippedCopy)
		}
		if custody.SkipsLoginFileSync() {
			return s, true
		}
		reply := cuReply{kind: cuReplyCopy, copy: cuCopyOf(home)}
		if s.worker.held {
			reply = cuReply{kind: cuReplyRefused}
		}
		s.flights[cuConnSync] = modelSome(cuFlight{kind: cuKindReadCopy, reply: reply})
		s.sync = cuSyncPh{kind: cuSyncReading}
	case cuActSyncDecide:
		if s.sync.kind != cuSyncDecide {
			return last, false
		}
		copy := s.sync.copy
		var canonical modelOpt[cuGrant]
		if s.pgen[s.sess] > 0 {
			canonical = modelSome(cuGrant{s.sess, s.pgen[s.sess]})
		}
		canonicalSnapshot, copySnapshot := m.snapshot(canonical), m.snapshot(copy)
		switch Reconcile(&canonicalSnapshot, &copySnapshot) {
		case SyncActionPull:
			if !m.trueCustody(&s).HoldsPullableCopy() {
				cuSet(&s.ghost, cuGNonLoginPull)
			}
			if !copy.ok {
				return last, false
			}
			if copy.v.owner != s.sess {
				cuSet(&s.ghost, cuGPullAcross)
			}
			cuSet(&s.witness, cuWPulled)
			m.adoptInto(&s, s.sess, copy.v.rot)
			s.sync = cuSyncPh{}
		case SyncActionPush:
			s.sync = cuSyncPh{kind: cuSyncPushSent, rot: s.pgen[s.sess]}
		case SyncActionNone:
			s.sync = cuSyncPh{}
		}
	case cuActPushArrive:
		if s.sync.kind != cuSyncPushSent {
			return last, false
		}
		rot := s.sync.rot
		refused := s.worker.held && m.mutant != cuMutantInstallIgnoresHold
		reply := cuReply{kind: cuReplyRefused}
		if !refused {
			if s.worker.held {
				cuSet(&s.ghost, cuGInstallHeld)
			}
			if !s.home.ok {
				return last, false
			}
			home := s.home.v
			reply = cuReply{kind: cuReplyDone}
			switch home.login.kind {
			case cuLoginLink:
				if m.mutant == cuMutantWriteThroughLink {
					cuSet(&s.ghost, cuGWriteThrough)
					s.pgen[home.login.to] = rot
				} else {
					// The write is refused: it would go through a link.
					reply = cuReply{kind: cuReplyRefused}
				}
			case cuLoginCopy:
				if rot > home.login.rot || home.login.owner != s.sess {
					cuSet(&s.witness, cuWPushed)
					home.login = cuCopyLogin(s.sess, rot)
					s.home = modelSome(home)
				}
			case cuLoginAbsent:
				home.login = cuCopyLogin(s.sess, rot)
				s.home = modelSome(home)
			}
		}
		s.flights[cuConnSync] = modelSome(cuFlight{kind: cuKindInstall, reply: reply})
		s.sync = cuSyncPh{kind: cuSyncPushReplying}
	case cuActStopBegin:
		s.budget.stops--
		s.stop = cuStop{path: modelSome(action.path), ph: cuStopPh{kind: cuStopRequested}}
	case cuActStopWorker:
		s.worker.writer = false
		s.worker.alive = false
		s.worker.held = false
		s.stop.ph = cuStopPh{kind: cuStopWriterGone}
	case cuActHarvestSend:
		if !s.home.ok {
			return last, false
		}
		s.flights[cuConnHarvest] = modelSome(cuFlight{
			kind:  cuKindHarvestRead,
			reply: cuReply{kind: cuReplyCopy, copy: cuCopyOf(s.home.v)},
		})
		s.stop.ph = cuStopPh{kind: cuStopReading}
	case cuActHarvestApply:
		if s.stop.ph.kind != cuStopRead {
			return last, false
		}
		copy := s.stop.ph.copy
		writerGone := !s.worker.writer
		if !writerGone {
			cuSet(&s.ghost, cuGLiveWriter)
		}
		if _, adopt := m.harvest(&s, copy, writerGone).(HarvestAdopt); adopt && copy.ok {
			if copy.v.owner != s.sess {
				cuSet(&s.ghost, cuGHarvestAcross)
			}
			cuSet(&s.witness, cuWHarvestAdopts)
			m.adoptInto(&s, s.sess, copy.v.rot)
		}
		s.stop.ph = cuStopPh{kind: cuStopHarvested}
	case cuActStopFinish:
		m.finishStop(&s)
	case cuActMoveBegin:
		s.budget.moves--
		s.mv = modelSome(cuMvCapturing)
		s.dest = m.init.dest
		s.worker.candidate = modelSome(cuCandidate{dest: s.dest, rot: s.pgen[s.dest], link: m.legacyCandidateLink})
		s.rows[cuMoveID] = modelSome(s.sess)
		if m.mutant == cuMutantStageBeforeAdmission && s.home.ok {
			// The destination's login is written into the live home.
			home := s.home.v
			home.login = cuCopyLogin(s.dest, s.pgen[s.dest])
			s.home = modelSome(home)
		}
	case cuActMoveRestart:
		s.mv = modelSome(cuMvDestinationStarting)
		switch {
		case !s.worker.candidate.ok || s.worker.wal || s.worker.reload.kind == cuReloadApplying:
			// A retry after the log: the answer is the same.
			s.flights[cuConnMove] = modelSome(cuFlight{kind: cuKindRestart, reply: cuReply{kind: cuReplyDone}})
		case m.reload:
			s.worker.reload = cuReload{kind: cuReloadArrived}
			s.worker.held = true
		default:
			// The worker's whole reload as one step.
			s.worker.writer = false
			m.capture(&s)
			for step := uint8(0); step <= 5; step++ {
				m.apply(&s, step)
			}
			s.flights[cuConnMove] = modelSome(cuFlight{kind: cuKindRestart, reply: cuReply{kind: cuReplyDone}})
		}
	case cuActMoveRestartBusy:
		s.budget.busy--
		s.mv = modelSome(cuMvDestinationStarting)
		s.flights[cuConnMove] = modelSome(cuFlight{kind: cuKindRestart, reply: cuReply{kind: cuReplyRefused}})
	case cuActMoveFail:
		s.mv = modelSome(cuMvFailed)
	case cuActMoveFinish:
		s.mv = modelSome(cuMvCompleted)
		s.sess = s.dest
	case cuActReap:
		s.worker.writer = false
		s.worker.reload = cuReload{kind: cuReloadReaped}
	case cuActCapture:
		m.capture(&s)
		if s.worker.reload.kind == cuReloadReaped {
			s.worker.reload = cuReload{kind: cuReloadCaptured}
		}
	case cuActWriteWal:
		s.worker.wal = true
		s.worker.reload = cuApplying(0)
		s.flights[cuConnMove] = modelSome(cuFlight{kind: cuKindRestart, reply: cuReply{kind: cuReplyDone}})
	case cuActApply:
		if s.worker.reload.kind != cuReloadApplying {
			return last, false
		}
		m.apply(&s, s.worker.reload.step)
	case cuActDrainStart:
		s.budget.drains--
		s.drain = cuDrain{ph: cuDrainPh{kind: cuDrainReading}}
		reply := m.page(&s, modelOpt[uint8]{})
		if reply.kind == cuReplyPage && reply.more {
			cuSet(&s.witness, cuWPaged)
		}
		s.flights[cuConnDrain] = modelSome(cuFlight{kind: cuKindReadPage, reply: reply})
	case cuActDrainAckSend:
		if s.drain.ph.kind != cuDrainAdopted {
			return last, false
		}
		id, receipt, more := s.drain.ph.id, s.drain.ph.receipt, s.drain.ph.more
		reply := m.ackEffect(&s, id, receipt)
		s.flights[cuConnDrain] = modelSome(cuFlight{kind: cuKindAck, reply: reply})
		s.drain.ph = cuDrainPh{kind: cuDrainAcking, id: id, more: more}
	case cuActPick:
		s.budget.picks--
		cuSet(&s.witness, cuWPicked)
		custody := CopiedLoginCustody(m.kind, LoginSchemeNativeFile)
		missing := NativeLoginMissing(custody, false, m.suppliesKey)
		eligible := !missing || m.mutant == cuMutantEligibleWithoutFile
		if eligible && !m.suppliesKey {
			cuSet(&s.ghost, cuGLoginlessPick)
		}
		_, hasLogin := CodexLoginFromFile(CustodyLoginFileAbsent{})
		strips := hasLogin || m.mutant == cuMutantAbsentLoginIsChatGpt
		if strips && m.suppliesKey {
			cuSet(&s.ghost, cuGKeyStripped)
		}
	}
	return s, true
}

func (m custodian) Properties() []cuProperty {
	ghost := func(name string, bit uint32) cuProperty {
		return cuAlways(name, func(s cuState) bool { return s.ghost&bit == 0 })
	}
	witness := func(name string, bit uint32) cuProperty {
		return cuSometimes(name, func(s cuState) bool { return s.witness&bit != 0 })
	}
	lostSome := func(name string, kind cuKind, refused bool) cuProperty {
		reply := cuReply{kind: cuReplyDone}
		if refused {
			reply = cuReply{kind: cuReplyRefused}
		}
		return cuSometimes(name, func(s cuState) bool {
			return s.lost&cuLoseBit(kind, reply) != 0
		})
	}
	return []cuProperty{
		// The newest grant ever issued is held by the profile, a staged copy,
		// or a receipt a row authorizes; a read that failed on the way out is
		// reported instead.
		cuAlways("newest_grant_is_held", func(s cuState) bool {
			if s.excused {
				return true
			}
			for owner := uint8(0); owner < 2; owner++ {
				if !s.exists[owner] || s.hw[owner] == 0 {
					continue
				}
				best := s.pgen[owner]
				if s.home.ok && s.home.v.login.kind == cuLoginCopy && s.home.v.login.owner == owner {
					best = max(best, s.home.v.login.rot)
				}
				for op, receipt := range s.worker.receipts {
					if receipt.ok && receipt.v.owner == owner && !receipt.v.foreign &&
						s.rows[op].ok && s.rows[op].v == owner {
						best = max(best, receipt.v.rot)
					}
				}
				if best < s.hw[owner] {
					return false
				}
			}
			return true
		}),
		// A receipt a Move made always has the row that authorizes it.
		cuAlways("receipts_have_authority", func(s cuState) bool {
			for op, receipt := range s.worker.receipts {
				if receipt.ok && !receipt.v.foreign && !s.rows[op].ok {
					return false
				}
			}
			return true
		}),
		// Once the worker is quiet, the login, any link and the ownership
		// record name one profile.
		cuAlways("home_belongs_to_one_profile", func(s cuState) bool {
			if !s.home.ok {
				return true
			}
			if !s.worker.alive ||
				s.worker.reload.kind != cuReloadIdle ||
				s.worker.wal ||
				(s.stop.ph.kind != cuStopIdle && s.stop.ph.kind != cuStopFinished) {
				return true
			}
			home := s.home.v
			switch home.login.kind {
			case cuLoginAbsent:
				return true
			case cuLoginCopy:
				return home.login.owner == home.ownership
			case cuLoginLink:
				return home.login.to == home.ownership
			}
			panic("unclassified login")
		}),
		ghost("link_is_never_written_through", cuGWriteThrough),
		ghost("sync_never_skips_a_copy", cuGSkippedCopy),
		ghost("sync_never_pulls_across_profiles", cuGPullAcross),
		ghost("harvest_never_adopts_across_profiles", cuGHarvestAcross),
		ghost("receipt_deleted_only_after_install", cuGReceiptEarly),
		ghost("row_cleared_only_after_acknowledgement", cuGRowEarly),
		ghost("only_authorized_receipts_are_adopted", cuGUnauthorized),
		ghost("no_install_during_a_reload_hold", cuGInstallHeld),
		ghost("harvest_only_after_the_writer_is_gone", cuGLiveWriter),
		ghost("sync_never_pulls_a_non_login", cuGNonLoginPull),
		ghost("no_launch_with_a_loginless_profile", cuGLoginlessPick),
		ghost("restore_never_writes_through_a_link", cuGRestoreLink),
		ghost("restore_never_replaces_a_newer_login", cuGRestoreDowngrade),
		ghost("prune_only_when_absence_is_proven", cuGPrunedLive),
		ghost("a_key_the_target_supplies_stays", cuGKeyStripped),
		// Every execution ends with nothing half done.
		cuAlways("terminal_states_hold_no_open_work", func(s cuState) bool {
			if !m.terminal(s) || !s.home.ok {
				return true
			}
			if !(s.drain.ph.kind == cuDrainIdle &&
				s.sync.kind == cuSyncIdle &&
				!s.flights[0].ok && !s.flights[1].ok && !s.flights[2].ok && !s.flights[3].ok &&
				(s.stop.ph.kind == cuStopIdle || s.stop.ph.kind == cuStopFinished) &&
				s.worker.alive &&
				s.worker.reload.kind == cuReloadIdle &&
				!s.worker.wal) {
				return false
			}
			if s.mv.ok {
				switch s.mv.v {
				case cuMvCapturing, cuMvDestinationStarting, cuMvDestinationOwns:
					return false
				case cuMvCompleted, cuMvFailed:
				}
			}
			return true
		}),
		witness("daemon_crash_fired", cuWDaemonCrash),
		witness("worker_crash_fired", cuWWorkerCrash),
		witness("daemon_crash_during_drain", cuWCrashDraining),
		witness("daemon_crash_during_paging", cuWCrashPaging),
		witness("worker_crash_after_arrival", cuWCutArrived),
		witness("worker_crash_after_reap", cuWCutReaped),
		witness("worker_crash_after_capture", cuWCutCaptured),
		witness("worker_crash_before_apply_clear", cuWCutApply),
		witness("worker_crash_before_apply_overlay", cuWCutApply<<1),
		witness("worker_crash_before_apply_relink", cuWCutApply<<2),
		witness("worker_crash_before_apply_restore", cuWCutApply<<3),
		witness("worker_crash_before_apply_ownership", cuWCutApply<<4),
		witness("worker_crash_before_apply_finish", cuWCutApply<<5),
		witness("harness_refreshes_a_copy", cuWRefreshed),
		witness("harvest_adopts", cuWHarvestAdopts),
		witness("stop_removes_the_home", cuWStopRemoves),
		witness("stop_restages_the_home", cuWRestaged),
		witness("receipt_is_adopted", cuWReceiptAdopted),
		witness("row_is_pruned", cuWRowPruned),
		witness("row_is_cleared_after_acknowledgement", cuWRowCleared),
		witness("drain_pages", cuWPaged),
		witness("reload_completes", cuWReloadDone),
		witness("sync_pulls", cuWPulled),
		witness("sync_pushes", cuWPushed),
		witness("restore_writes", cuWRestored),
		witness("a_link_is_replaced", cuWLinkReplaced),
		witness("a_profile_is_picked", cuWPicked),
		cuSometimes("a_link_points_at_another_profile", func(s cuState) bool {
			return s.home.ok && s.home.v.login.kind == cuLoginLink && s.home.v.login.to != s.sess
		}),
		witness("a_restart_is_refused", cuWMoveRefused),
		lostSome("reply_lost_read_page", cuKindReadPage, false),
		lostSome("reply_lost_ack", cuKindAck, false),
		lostSome("refusal_lost_ack", cuKindAck, true),
		lostSome("reply_lost_read_copy", cuKindReadCopy, false),
		lostSome("reply_lost_install", cuKindInstall, false),
		lostSome("reply_lost_harvest_read", cuKindHarvestRead, false),
		lostSome("reply_lost_restart", cuKindRestart, false),
		lostSome("refusal_lost_restart", cuKindRestart, true),
	}
}

func (s cuState) Clone() cuState { return s }
func (s cuState) Key() string {
	b := make([]byte, 0, 2048)
	b = append(b, "exists="...)
	for _, v1 := range s.exists {
		b = strconv.AppendBool(b, v1)
		b = append(b, '/')
	}
	b = append(b, '\n')
	b = append(b, "pgen="...)
	for _, v2 := range s.pgen {
		b = strconv.AppendInt(b, int64(v2), 10)
		b = append(b, '/')
	}
	b = append(b, '\n')
	b = append(b, "hw="...)
	for _, v3 := range s.hw {
		b = strconv.AppendInt(b, int64(v3), 10)
		b = append(b, '/')
	}
	b = append(b, '\n')
	b = append(b, "home="...)
	b = strconv.AppendBool(b, s.home.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.home.v.login.kind), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.home.v.login.owner), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.home.v.login.rot), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.home.v.login.to), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.home.v.ownership), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "worker="...)
	b = strconv.AppendBool(b, s.worker.alive)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.worker.writer)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.worker.wal)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.worker.candidate.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.worker.candidate.v.dest), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.worker.candidate.v.rot), 10)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.worker.candidate.v.link)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.worker.reload.kind), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.worker.reload.step), 10)
	b = append(b, '/')
	for _, v4 := range s.worker.receipts {
		b = strconv.AppendBool(b, v4.ok)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v4.v.owner), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v4.v.rot), 10)
		b = append(b, '/')
		b = strconv.AppendBool(b, v4.v.foreign)
		b = append(b, '/')
	}
	b = strconv.AppendBool(b, s.worker.held)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "rows="...)
	for _, v5 := range s.rows {
		b = strconv.AppendBool(b, v5.ok)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v5.v), 10)
		b = append(b, '/')
	}
	b = append(b, '\n')
	b = append(b, "mv="...)
	b = strconv.AppendBool(b, s.mv.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.mv.v), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "dest="...)
	b = strconv.AppendInt(b, int64(s.dest), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "sess="...)
	b = strconv.AppendInt(b, int64(s.sess), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "drain="...)
	b = strconv.AppendInt(b, int64(s.drain.ph.kind), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.drain.ph.id), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.drain.ph.receipt.owner), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.drain.ph.receipt.rot), 10)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.drain.ph.receipt.foreign)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.drain.ph.more)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.drain.cursor.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.drain.cursor.v), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.drain.seen), 10)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.drain.deferred)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.drain.rpcFailed)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "sync="...)
	b = strconv.AppendInt(b, int64(s.sync.kind), 10)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.sync.copy.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.sync.copy.v.owner), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.sync.copy.v.rot), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.sync.rot), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "stop="...)
	b = strconv.AppendBool(b, s.stop.path.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stop.path.v), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stop.ph.kind), 10)
	b = append(b, '/')
	b = strconv.AppendBool(b, s.stop.ph.copy.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stop.ph.copy.v.owner), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stop.ph.copy.v.rot), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "flights="...)
	for _, v6 := range s.flights {
		b = strconv.AppendBool(b, v6.ok)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.kind), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.kind), 10)
		b = append(b, '/')
		b = strconv.AppendBool(b, v6.v.reply.item.ok)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.item.v.id), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.item.v.receipt.owner), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.item.v.receipt.rot), 10)
		b = append(b, '/')
		b = strconv.AppendBool(b, v6.v.reply.item.v.receipt.foreign)
		b = append(b, '/')
		b = strconv.AppendBool(b, v6.v.reply.more)
		b = append(b, '/')
		b = strconv.AppendBool(b, v6.v.reply.deferred)
		b = append(b, '/')
		b = strconv.AppendBool(b, v6.v.reply.copy.ok)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.copy.v.owner), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(v6.v.reply.copy.v.rot), 10)
		b = append(b, '/')
	}
	b = append(b, '\n')
	b = append(b, "observed="...)
	b = strconv.AppendBool(b, s.observed.ok)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.observed.v.kind), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.observed.v.owner), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.observed.v.rot), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.observed.v.to), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "budget="...)
	b = strconv.AppendInt(b, int64(s.budget.crash), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.workerCrash), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.lost), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.refresh), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.syncs), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.stops), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.moves), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.drains), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.busy), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.budget.picks), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "ghost="...)
	b = strconv.AppendInt(b, int64(s.ghost), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "witness="...)
	b = strconv.AppendInt(b, int64(s.witness), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "lost="...)
	b = strconv.AppendInt(b, int64(s.lost), 10)
	b = append(b, '/')
	b = append(b, '\n')
	b = append(b, "excused="...)
	b = strconv.AppendBool(b, s.excused)
	b = append(b, '/')
	b = append(b, '\n')
	return string(b)
}

type cuProperty struct {
	name      string
	reachable bool
	condition func(cuState) bool
}

func cuAlways(name string, condition func(cuState) bool) cuProperty {
	return cuProperty{name: name, condition: condition}
}
func cuSometimes(name string, condition func(cuState) bool) cuProperty {
	return cuProperty{name: name, reachable: true, condition: condition}
}
func (m custodian) Name() string { return "custody" }
func (m custodian) Moves(s cuState) iter.Seq2[string, cuState] {
	return func(yield func(string, cuState) bool) {
		for _, action := range m.Actions(s) {
			if next, ok := m.NextState(s.Clone(), action); ok && !yield(action.String(), next) {
				return
			}
		}
	}
}
func (m custodian) terminal(s cuState) bool {
	for _, action := range m.Actions(s) {
		if _, ok := m.NextState(s, action); ok {
			return false
		}
	}
	return true
}
func (m custodian) system() *modelcheck.System[cuState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	for _, p := range m.Properties() {
		if p.reachable {
			sys.Reachable(p.name, p.condition)
		} else {
			sys.Invariant(p.name, func(s cuState) error {
				if !p.condition(s) {
					return fmt.Errorf("condition failed")
				}
				return nil
			})
		}
	}
	return sys
}
func cuNoViolation(t *testing.T, res modelcheck.Result[cuState], name string) {
	t.Helper()
	if v, ok := res.Violation(name); ok {
		t.Errorf("%s", modelcheck.FormatViolation(v))
	}
}
func cuViolation(t *testing.T, res modelcheck.Result[cuState], name string) string {
	t.Helper()
	v, ok := res.Violation(name)
	if !ok {
		t.Errorf("expected violation %s", name)
		return ""
	}
	return modelcheck.FormatViolation(v)
}
func (m custodian) canPush() bool {
	if !m.init.home.ok {
		return false
	}
	login := m.init.home.v.login
	return login.kind == cuLoginCopy && login.owner == m.init.sess && login.rot < m.init.pgen[login.owner]
}

// faultWitnesses are the fault witnesses this scenario must reach, derived
// from what it can do: both crashes, a lost reply for each kind of request it
// can send, a lost refusal for each kind it can be refused, a worker crash at
// each cut of the reload, and a daemon crash while it drains and pages.
// Adding an action to a scenario adds its witness.
func (m custodian) faultWitnesses() []string {
	witnesses := []string{"daemon_crash_fired", "worker_crash_fired"}
	receiptsAtStart := 0
	for _, receipt := range m.init.worker.receipts {
		if receipt.ok {
			receiptsAtStart++
		}
	}
	if m.drain {
		witnesses = append(witnesses, "reply_lost_read_page", "daemon_crash_during_drain")
		// A receipt exists to acknowledge only when a copy can be captured.
		if receiptsAtStart > 0 || (m.init.home.ok && m.init.home.v.login.kind == cuLoginCopy) {
			witnesses = append(witnesses, "reply_lost_ack")
		}
		if receiptsAtStart >= 2 {
			witnesses = append(witnesses, "daemon_crash_during_paging")
		}
		if m.unserializedJobs {
			witnesses = append(witnesses, "refusal_lost_ack")
		}
	}
	if m.reload || (m.drain && m.init.budget.moves > 0) {
		witnesses = append(witnesses, "reply_lost_restart")
	}
	if m.reload {
		witnesses = append(witnesses,
			"worker_crash_after_arrival",
			"worker_crash_after_reap",
			"worker_crash_after_capture",
			"worker_crash_before_apply_clear",
			"worker_crash_before_apply_overlay",
			"worker_crash_before_apply_relink",
			"worker_crash_before_apply_restore",
			"worker_crash_before_apply_ownership",
			"worker_crash_before_apply_finish")
	}
	if m.init.budget.busy > 0 {
		witnesses = append(witnesses, "refusal_lost_restart")
	}
	if m.sync && m.init.budget.syncs > 0 {
		// Only a session the sync reads can lose the reply.
		if !m.custody(&m.init).SkipsLoginFileSync() || m.write == cuWritePlainRename {
			witnesses = append(witnesses, "reply_lost_read_copy")
		}
		if m.canPush() {
			witnesses = append(witnesses, "reply_lost_install")
		}
	}
	for _, path := range m.paths {
		if m.callsHarvest(path) {
			witnesses = append(witnesses, "reply_lost_harvest_read")
			break
		}
	}
	return witnesses
}

// ---- the checks ----------------------------------------------------------------

func cuRun(t *testing.T, model custodian) modelcheck.Result[cuState] {
	t.Helper()
	res := model.system().Explore(modelcheck.Options{MaxStates: 5_000_000})
	if res.Truncated {
		t.Error("exploration truncated")
	}
	return res
}

// cuKnownDefects are the properties production does not satisfy yet, with the
// scenarios that show it; each has a known-defect test below.
func cuKnownDefects(name string) []string {
	switch name {
	// The harvest runs on Park and in-place Move alone.
	case "stop":
		return []string{"newest_grant_is_held"}
	}
	return nil
}

// cuRequiredWitnesses are the reachability witnesses a scenario must reach
// besides its faults.
func cuRequiredWitnesses(name string) []string {
	switch name {
	case "stop":
		return []string{
			"harness_refreshes_a_copy",
			"harvest_adopts",
			"stop_removes_the_home",
			"stop_restages_the_home",
			"sync_pulls",
			"sync_pushes",
		}
	case "stop_fixed":
		return []string{"harvest_adopts", "stop_removes_the_home", "stop_restages_the_home"}
	case "link":
		return []string{"a_link_is_replaced", "stop_removes_the_home", "harvest_adopts"}
	case "link_resolving":
		return []string{"harness_refreshes_a_copy", "stop_removes_the_home"}
	case "scheme":
		return nil
	case "reload_switch", "reload_busy":
		return []string{
			"reload_completes",
			"sync_pulls",
			"receipt_is_adopted",
			"row_is_cleared_after_acknowledgement",
		}
	case "reload_busy_refused":
		return []string{"a_restart_is_refused"}
	case "reload_link":
		return []string{"reload_completes"}
	case "reload_same":
		return []string{"reload_completes", "restore_writes", "receipt_is_adopted"}
	case "stop_during_reload_guarded":
		return []string{"stop_removes_the_home"}
	case "drain":
		return []string{"drain_pages", "receipt_is_adopted", "row_is_pruned", "row_is_cleared_after_acknowledgement"}
	case "eligibility", "eligibility_with_key":
		return []string{"a_profile_is_picked"}
	}
	return nil
}

func cuCheckScenario(t *testing.T, name string, scenario cuScenario) {
	t.Helper()
	model := scenario(cuMutantNone)
	properties := model.Properties()
	faults := model.faultWitnesses()
	checker := cuRun(t, model)
	cuNoViolation(t, checker, "acyclic")
	known := cuKnownDefects(name)
	for _, property := range properties {
		if !property.reachable && !cuContains(known, property.name) {
			cuNoViolation(t, checker, property.name)
		}
	}
	for _, witness := range append(faults, cuRequiredWitnesses(name)...) {
		if _, found := checker.Witness(witness); !found {
			t.Errorf("scenario %s never reaches %s", name, witness)
		}
	}
	for _, defect := range known {
		if _, found := checker.Violation(defect); !found {
			t.Errorf("scenario %s: known defect %s no longer reproduces; promote it", name, defect)
		}
	}
	t.Logf("%s: %d edges, %d states", name, checker.Edges, checker.States)
}

func cuContains(list []string, name string) bool {
	for _, item := range list {
		if item == name {
			return true
		}
	}
	return false
}

// No scenario or test can turn a fault off: the model refuses to start.
func TestLoginCustodyMachineAModelWithAFaultOffIsRefused(t *testing.T) {
	t.Parallel()
	model := cuStopScenario(cuMutantNone)
	model.init.budget.lost = 0
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("a model with a fault off was not refused")
		}
		if !strings.Contains(fmt.Sprint(recovered), "may not disable a fault") {
			t.Fatalf("unexpected panic: %v", recovered)
		}
	}()
	_ = model.InitStates()
}

func TestLoginCustodyMachineStopScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "stop", cuStopScenario)
}

func TestLoginCustodyMachineStopFixedScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "stop_fixed", cuStopFixed)
}

func TestLoginCustodyMachineLinkScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "link", cuLinkScenario)
}

func TestLoginCustodyMachineLinkResolvingScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "link_resolving", cuLinkResolving)
}

func TestLoginCustodyMachineSchemeScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "scheme", cuScheme)
}

func TestLoginCustodyMachineReloadSwitchScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_switch", cuReloadSwitch)
}

func TestLoginCustodyMachineReloadBusyScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_busy", cuReloadBusy)
}

func TestLoginCustodyMachineReloadLinkScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_link", cuReloadLink)
}

func TestLoginCustodyMachineReloadSameScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_same", cuReloadSame)
}

func TestLoginCustodyMachineStopDuringReloadGuardedScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "stop_during_reload_guarded", cuStopDuringReloadGuarded)
}

func TestLoginCustodyMachineDrainScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "drain", cuDrainScenario)
}

func TestLoginCustodyMachineEligibilityScenarios(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "eligibility", cuEligibility)
	cuCheckScenario(t, "eligibility_with_key", cuEligibilityWithKey)
}

func TestLoginCustodyMachineParkScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "park", cuPark)
}

func TestLoginCustodyMachineParkMixedScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "park_mixed", cuParkMixed)
}

func TestLoginCustodyMachineLinkStaleScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "link_stale", cuLinkStale)
}

func TestLoginCustodyMachineReloadSameStaleScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_same_stale", cuReloadSameStale)
}

func TestLoginCustodyMachineReloadLinkSameScenario(t *testing.T) {
	t.Parallel()
	cuCheckScenario(t, "reload_link_same", cuReloadLinkSame)
}

type cuMutantRow struct {
	mutant   cuMutant
	scenario cuScenario
	property string
}

// cuMutantRows is one mutant per catalogued defect that a pure decision can
// express, with the property it breaks and the smallest scenario that shows
// it.
func cuMutantRows() []cuMutantRow {
	return []cuMutantRow{
		// G7-4 (#1698): capture after the overlay.
		{cuMutantCaptureAfterOverlay, cuReloadSwitch, "newest_grant_is_held"},
		// G7-4 (#1699): only Codex copies are captured.
		{cuMutantCaptureOnlyCodex, cuReloadSwitch, "newest_grant_is_held"},
		// G7-4/G7-5: capture before the bridge is reaped.
		{cuMutantCaptureBeforeReap, cuReloadSwitch, "harvest_only_after_the_writer_is_gone"},
		// G7-5: recovery captures a partly promoted home.
		{cuMutantRecaptureOnRollForward, cuReloadSwitch, "harvest_never_adopts_across_profiles"},
		{cuMutantRecaptureOnRollForward, cuReloadSwitch, "newest_grant_is_held"},
		// G7-1 (#1633): the park does not harvest.
		{cuMutantParkSkipsHarvest, cuPark, "newest_grant_is_held"},
		// G7-2 (#1638): the pull ignores the ownership record.
		{cuMutantHarvestIgnoresOwnership, cuParkMixed, "harvest_never_adopts_across_profiles"},
		// G7-2 (#1638): destination files staged into the live home.
		{cuMutantStageBeforeAdmission, cuReloadBusy, "home_belongs_to_one_profile"},
		{cuMutantStageBeforeAdmission, cuReloadBusy, "sync_never_pulls_across_profiles"},
		// G7-2 (#1638): sync ignores the in-place Move fence. The worker's
		// hold has lifted before the daemon records the Move, so only the
		// fence keeps the pull from taking the destination's login.
		{cuMutantSyncIgnoresFence, cuReloadSwitch, "sync_never_pulls_across_profiles"},
		// G7-3: a late install lands during the hold.
		{cuMutantInstallIgnoresHold, cuUnserializedPushing, "no_install_during_a_reload_hold"},
		// G7-6: acknowledgement deletes a receipt that changed.
		{cuMutantAckUnconditional, cuUnserialized, "receipt_deleted_only_after_install"},
		// G7-6: a backlog read as one page.
		{cuMutantSinglePageScan, cuDrainScenario, "receipts_have_authority"},
		// G7-6: a scan that could not list is read as complete.
		{cuMutantPruneOnDeferredScan, cuUnserialized, "prune_only_when_absence_is_proven"},
		// G7-6: restoration through a link, and over a newer destination.
		{cuMutantRestoreFollowsLink, cuReloadLinkSame, "restore_never_writes_through_a_link"},
		{cuMutantRestoreOverNewer, cuReloadSameStale, "restore_never_replaces_a_newer_login"},
		// G7-7: the receipt's own identity authorizes it.
		{cuMutantAuthorizeByWorkerIdentity, cuDrainScenario, "only_authorized_receipts_are_adopted"},
		// G7-7: the row goes before the acknowledgement.
		{cuMutantClearRowBeforeAck, cuDrainScenario, "receipts_have_authority"},
		{cuMutantClearRowBeforeAck, cuDrainScenario, "row_cleared_only_after_acknowledgement"},
		// G7-7: a row is pruned while its Move is active.
		{cuMutantPruneIgnoresMoveActive, cuDrainScenario, "receipts_have_authority"},
		// G6-6 (#1322): the pull's scheme from a second source.
		{cuMutantSkipFromSecondSource, cuScheme, "sync_never_pulls_a_non_login"},
		// G6-7 / G8-2: an inline key read as a native login.
		{cuMutantInlineKeyIsNativeLogin, cuScheme, "sync_never_pulls_a_non_login"},
		// G2-8 / G1-3: custody read from the harness, not the file.
		{cuMutantCustodyIgnoresObservation, cuLinkScenario, "sync_never_skips_a_copy"},
		{cuMutantCustodyIgnoresObservation, cuLinkScenario, "newest_grant_is_held"},
		// A link seen once and trusted.
		{cuMutantStaleObservationOverrides, cuLinkScenario, "sync_never_skips_a_copy"},
		// G1-3: a push written through a link.
		{cuMutantWriteThroughLink, cuLinkStale, "link_is_never_written_through"},
		// G8-4 (#1632): a loginless profile is picked.
		{cuMutantEligibleWithoutFile, cuEligibility, "no_launch_with_a_loginless_profile"},
		// G8-3: an absent login file strips the key the target supplies.
		{cuMutantAbsentLoginIsChatGpt, cuEligibilityWithKey, "a_key_the_target_supplies_stays"},
	}
}

func cuAssertMutantsCaught(t *testing.T, group string) {
	t.Helper()
	for _, row := range cuMutantRows() {
		model := row.scenario(row.mutant)
		if cuMutantGroup(model, row.mutant) != group {
			continue
		}
		checker := cuRun(t, model)
		t.Logf("%v -> %s: %v", row.mutant, row.property, cuViolation(t, checker, row.property))
	}
}

// cuMutantGroup is which test runs a mutant: the largest scenarios run apart
// so that each test stays under its time budget.
func cuMutantGroup(model custodian, mutant cuMutant) string {
	switch {
	case model.unserializedJobs:
		return "unserialized"
	case model.reload && model.sync && model.drain:
		return "reload"
	case model.reload:
		return "reload_small"
	case model.drain || mutant == cuMutantClearRowBeforeAck:
		return "drain"
	}
	return "custody"
}

func TestLoginCustodyMachineMutantsOfCustody(t *testing.T) {
	t.Parallel()
	cuAssertMutantsCaught(t, "custody")
}

func TestLoginCustodyMachineMutantsOfTheDrain(t *testing.T) {
	t.Parallel()
	cuAssertMutantsCaught(t, "drain")
}

func TestLoginCustodyMachineMutantsOfTheReload(t *testing.T) {
	t.Parallel()
	cuAssertMutantsCaught(t, "reload")
	cuAssertMutantsCaught(t, "reload_small")
}

func TestLoginCustodyMachineMutantsWithoutJobSerialization(t *testing.T) {
	t.Parallel()
	cuAssertMutantsCaught(t, "unserialized")
}

// Every mutant row is run by exactly one of the tests above.
func TestLoginCustodyMachineEveryMutantRowHasAGroup(t *testing.T) {
	t.Parallel()
	for _, row := range cuMutantRows() {
		group := cuMutantGroup(row.scenario(row.mutant), row.mutant)
		if !cuContains([]string{"custody", "drain", "reload", "reload_small", "unserialized"}, group) {
			t.Errorf("mutant %v has group %q", row.mutant, group)
		}
	}
}

// cuNoMutant: properties no mutant of a production decision breaks, with the
// reason.
var cuNoMutant = [][2]string{{
	"terminal_states_hold_no_open_work",
	"a property of the model's own procedures, kept by the acyclicity check and the settled check in " +
		"every scenario; production has no decision to mutate",
}}

// Every always-property has a mutant that breaks it, or a stated reason.
func TestLoginCustodyMachineEveryPropertyHasAMutantOrAReason(t *testing.T) {
	t.Parallel()
	rows := cuMutantRows()
	for _, property := range cuStopScenario(cuMutantNone).Properties() {
		if property.reachable {
			continue
		}
		killed := false
		for _, row := range rows {
			if row.property == property.name {
				killed = true
			}
		}
		excused := false
		for _, entry := range cuNoMutant {
			if entry[0] == property.name {
				excused = true
			}
		}
		if !killed && !excused {
			t.Errorf("property %s has no mutant and no reason", property.name)
		}
		if killed && excused {
			t.Errorf("%s has both", property.name)
		}
	}
}

// ---- known defects ---------------------------------------------------------------

// Close, suspend, destroy, host destroy and worker replacement remove or
// overwrite a staged home without asking the harvest, so a grant a session
// refreshed and the sync has not yet pulled is lost. Park, which asks, is the
// control. The fix asks on every path. Tracked as #1833.
func TestLoginCustodyMachineKnownDefectHarvestGap(t *testing.T) {
	t.Parallel()
	for _, path := range []StopPath{
		StopPathClose,
		StopPathSuspend,
		StopPathDestroy,
		StopPathHostDestroy,
		StopPathWorkerReplacement,
	} {
		model := cuStopScenario(cuMutantNone)
		model.paths = []StopPath{path}
		t.Logf("%v: %v", path, cuViolation(t, cuRun(t, model), "newest_grant_is_held"))
		model.harvestEverywhere = true
		cuNoViolation(t, cuRun(t, model), "newest_grant_is_held")
	}
	park := cuStopScenario(cuMutantNone)
	park.paths = []StopPath{StopPathPark}
	cuNoViolation(t, cuRun(t, park), "newest_grant_is_held")
}

// The fix reads a stopped home. A worker a crash left half way through a
// reload has a login of one profile under the ownership record of another,
// and a harvest that cannot see the log adopts it across profiles.
func TestLoginCustodyMachineKnownDefectFixedHarvestReadsAHalfReplacedHome(t *testing.T) {
	t.Parallel()
	t.Logf("%v", cuViolation(t, cuRun(t, cuStopDuringReload(cuMutantNone)), "harvest_never_adopts_across_profiles"))
	cuNoViolation(t, cuRun(t, cuStopDuringReloadGuarded(cuMutantNone)), "harvest_never_adopts_across_profiles")
}

// `drain_retired_logins` prunes a row whose receipt it did not list, after
// asking whether the Move is still active. It asks at the end, after a scan
// that began earlier, so a drain that overlaps a Move's restart prunes the
// row of a receipt made after its scan passed. The session actor serializes
// credential jobs with the Move's restart, which keeps this from happening;
// the drain does not guard it itself.
func TestLoginCustodyMachineKnownDefectADrainThatOverlapsARestartPrunesTheRow(t *testing.T) {
	t.Parallel()
	model := cuReloadSwitch(cuMutantNone)
	model.unserializedJobs = true
	model.init.budget.syncs = 0
	t.Logf("%v", cuViolation(t, cuRun(t, model), "receipts_have_authority"))
	model.unserializedJobs = false
	cuNoViolation(t, cuRun(t, model), "receipts_have_authority")
}

// 1a18fa0c3: a drain that goes on pruning after an acknowledgement failed.
// With credential jobs serialized against the Move's restart the rest of the
// scan is as complete as ever, so no property can tell it from production;
// `ScanEnd.RpcFailed` bites only when nothing serializes the jobs.
func TestLoginCustodyMachineAFailedAcknowledgementDoesNotMakeASerializedScanUnsafe(t *testing.T) {
	t.Parallel()
	model := cuDrainScenario(cuMutantPruneAfterRpcFailure)
	checker := cuRun(t, model)
	for _, property := range model.Properties() {
		if !property.reachable {
			cuNoViolation(t, checker, property.name)
		}
	}
}

// Let a drain race the restart, with either a fresh page request or an
// acknowledgement of the matching receipt listed before the hold.
func TestLoginCustodyMachineReloadHoldBeforeWAL(t *testing.T) {
	t.Parallel()
	m := cuUnserialized(cuMutantNone)
	step := func(s cuState, kind cuActionKind) cuState {
		t.Helper()
		want := cuAction{kind: kind, conn: cuConnDrain}
		if !slices.Contains(m.Actions(s), want) {
			t.Fatalf("unreachable action %v", want)
		}
		next, ok := m.NextState(s, want)
		if !ok {
			t.Fatalf("rejected action %v", want)
		}
		return next
	}
	list := step(m.init, cuActMoveBegin)
	ack := step(step(list, cuActDrainStart), cuActDeliver)
	for _, action := range []cuActionKind{cuActMoveRestart, cuActReap, cuActCapture} {
		list, ack = step(list, action), step(ack, action)
		if list.worker.wal || ack.worker.wal {
			t.Fatalf("after %s: expected a pre-WAL request", cuActionNames[action])
		}
		page := step(list, cuActDrainStart).flights[cuConnDrain].v.reply
		if page.kind != cuReplyPage || !page.deferred || page.item.ok || page.more {
			t.Errorf("after %s: wanted an empty deferred page, got %+v", cuActionNames[action], page)
		}
		next := step(ack, cuActDrainAckSend)
		if next.flights[cuConnDrain].v.reply.kind != cuReplyRefused || next.worker.receipts != ack.worker.receipts {
			t.Errorf("after %s: acknowledgement was not refused with receipts intact", cuActionNames[action])
		}
	}
}

// The two same-profile reloads straddle the retired Kimi grant. Check
// adoption against the expiry in the bytes used for restoration.
func TestLoginCustodyMachineKimiExpiryOrdering(t *testing.T) {
	t.Parallel()
	check := func(scenario cuScenario, wantAdopt bool) {
		t.Helper()
		m := scenario(cuMutantNone)
		s := m.init
		login := s.home.v.login
		dest := s.pgen[login.owner]
		for _, rot := range []uint8{dest, login.rot} {
			parsed := CredentialSnapshotOf(HarnessKindKimi, m.grantBytes(login.owner, rot))
			cached := m.snapshot(modelSome(cuGrant{login.owner, rot}))
			if parsed.FreshnessEpochMs == nil || !cached.Equal(parsed) {
				t.Errorf("generation %d: adoption and restoration require the same Kimi expires_at", rot)
			}
		}
		if m.adoptInto(&s, login.owner, login.rot) != wantAdopt {
			t.Errorf("wrong Kimi expiry order for destination %d and receipt %d", dest, login.rot)
		}
	}
	check(cuReloadSame, true)
	check(cuReloadSameStale, false)
}
