// Port of mj-core/src/credentials/custody_machine.rs.
//
// Who holds a session's login, and what becomes of a session's copy when its
// staged home goes away.
//
// One module owns three decisions that used to be spread over seven crates:
//
//   - LoginCustody: does a session hold its own copy of the profile's login,
//     a link to the profile's file, a database export, or no login at all?
//     Staging, reload, the credential sync's skip rule, the staged-home
//     ownership probe and the harvest all ask here.
//   - HarvestDecision: may the copy in a stopped session's home be pulled
//     into the profile?
//   - The retired-login plan (Authorize, ReceiptPlanOf, ScanEnd.ProvesAbsence,
//     RestorePlanOf, AckPlanOf): how an in-place Move's receipt travels from
//     the worker to the profile.
//
// The model in custody_machine/model.rs runs these same functions under every
// ordering of crashes and lost replies it allows.

package core

import "path/filepath"

// Custody is how a session holds the profile's login.
type Custody int

const (
	// CustodyCopy: the session's staged home has a file of its own. The
	// harness in the session may refresh it; the sync pushes and pulls it.
	CustodyCopy Custody = iota
	// CustodyLinkedToProfile: the staged login is a link to the profile's own
	// file: one file, so there is nothing to reconcile and no copy to
	// harvest.
	CustodyLinkedToProfile
	// CustodyLinkedElsewhere: the staged login is a link to some other file.
	// The sync treats it like a link to the profile's (a write through any
	// link is refused), but it is not the profile's login and must not be
	// taken for it.
	CustodyLinkedElsewhere
	// CustodyDatabase: the harness keeps its logins in its own database. The
	// sync pushes a changed export and never pulls one.
	CustodyDatabase
	// CustodyNotALogin: the profile has no login file the sync handles: an
	// API key, an AWS chain, a local provider.
	CustodyNotALogin
)

// SkipsLoginFileSync: the sync leaves the login file of such a session alone.
func (c Custody) SkipsLoginFileSync() bool {
	switch c {
	case CustodyLinkedToProfile, CustodyLinkedElsewhere, CustodyNotALogin:
		return true
	case CustodyCopy, CustodyDatabase:
		return false
	}
	panic("unclassified custody")
}

// HoldsPullableCopy: the session holds a login file of its own that a
// harvest may read.
func (c Custody) HoldsPullableCopy() bool { return c == CustodyCopy }

// IsLinked: the session's login is a link, whatever it points at.
func (c Custody) IsLinked() bool {
	return c == CustodyLinkedToProfile || c == CustodyLinkedElsewhere
}

// LoginScheme is what the profile's authentication says about a login file,
// as far as custody cares.
type LoginScheme int

const (
	// LoginSchemeNativeFile: the harness's own login writes a credential
	// file.
	LoginSchemeNativeFile LoginScheme = iota
	// LoginSchemeNativeStore: the harness's logins live in its database.
	LoginSchemeNativeStore
	// LoginSchemeNoFile: anything else: no login file.
	LoginSchemeNoFile
)

// LoginSchemeOf is `LoginScheme::from(&AuthScheme)`.
func LoginSchemeOf(scheme AuthScheme) LoginScheme {
	switch scheme.(type) {
	case AuthSchemeNativeLogin:
		return LoginSchemeNativeFile
	case AuthSchemeNativeLoginStore:
		return LoginSchemeNativeStore
	case AuthSchemeApiKey, AuthSchemeInlineApiKey, AuthSchemeAwsCredentialChain, AuthSchemeCloudProvider, AuthSchemeNoAuthentication:
		return LoginSchemeNoFile
	}
	panic("unclassified auth scheme")
}

// LoginSchemeFromCachedSkip: the daemon caches, per profile, only whether
// the sync skips it, to keep a Codex configuration from being parsed on
// every tick. The scheme is recovered from that answer and the harness.
func LoginSchemeFromCachedSkip(kind HarnessKind, skips bool) LoginScheme {
	if skips {
		return LoginSchemeNoFile
	} else if kind.KeepsLoginsInDatabase() {
		return LoginSchemeNativeStore
	}
	return LoginSchemeNativeFile
}

// LinkObservation is where the staged home's login stands on a target.
//
//sumtype:decl
type LinkObservation interface {
	isLinkObservation()
}

// LinkObservationToBeStaged: nothing is staged yet; custody says what
// staging should make.
type LinkObservationToBeStaged struct{}

// LinkObservationAbsent: the login file is not there.
type LinkObservationAbsent struct{}

// LinkObservationRegular: the login is a regular file.
type LinkObservationRegular struct{}

// LinkObservationLink: the login is a link. PointsAt is where it points, or
// nil when the probe could only say that it is a link.
type LinkObservationLink struct{ PointsAt *string }

func (LinkObservationToBeStaged) isLinkObservation() {}
func (LinkObservationAbsent) isLinkObservation()     {}
func (LinkObservationRegular) isLinkObservation()    {}
func (LinkObservationLink) isLinkObservation()       {}

// TargetKind is the kind of target a session runs on, as far as linking
// goes.
type TargetKind int

const (
	// TargetKindLocalBare: a worker on this machine, outside any container.
	TargetKindLocalBare TargetKind = iota
	// TargetKindOther: every other target: containers, SSH, EC2.
	TargetKindOther
)

// LoginCustody is custody of a session's login.
//
// A link on disk is a fact whatever the profile's scheme says today, so it is
// judged first; a session an earlier release staged with a copy keeps
// CustodyCopy until it is staged again. Staging asks with
// LinkObservationToBeStaged: only a worker on this machine, for a harness
// that can share its login (SharesLocalLogin), links, and only where a staged
// login may be a link (loginMayLink, StagedLoginMayLink). owningProfileFile
// is the file a link must point at to be the profile's.
func LoginCustody(
	kind HarnessKind,
	loginMayLink bool,
	target TargetKind,
	scheme LoginScheme,
	link LinkObservation,
	owningProfileFile string,
) Custody {
	if observed, ok := link.(LinkObservationLink); ok && kind.SharesLocalLogin() {
		if observed.PointsAt != nil && !custodySamePath(*observed.PointsAt, owningProfileFile) {
			return CustodyLinkedElsewhere
		}
		return CustodyLinkedToProfile
	}
	switch scheme {
	case LoginSchemeNativeStore:
		return CustodyDatabase
	case LoginSchemeNoFile:
		return CustodyNotALogin
	case LoginSchemeNativeFile:
		_, toBeStaged := link.(LinkObservationToBeStaged)
		if toBeStaged && loginMayLink && target == TargetKindLocalBare && kind.SharesLocalLogin() {
			return CustodyLinkedToProfile
		}
		return CustodyCopy
	}
	panic("unclassified login scheme")
}

// custodySamePath compares paths as Rust's `PathBuf` equality does: by
// component.
func custodySamePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

// CopiedLoginCustody is custody of a login read from a regular file in a
// staged home: tells whether the profile signs in with a login file at all.
// Callers that hold no link observation ask this.
func CopiedLoginCustody(kind HarnessKind, scheme LoginScheme) Custody {
	return LoginCustody(kind, false, TargetKindOther, scheme, LinkObservationRegular{}, "")
}

// StopPath is every way a session's staged home leaves service.
// HarvestDecision is the same on each; what differs is whether the path
// asks.
type StopPath int

const (
	// StopPathPark: a sub-agent parks.
	StopPathPark StopPath = iota
	// StopPathInPlaceMove: an in-place Move retires the source harness.
	StopPathInPlaceMove
	// StopPathClose: a session closes.
	StopPathClose
	// StopPathSuspend: a session suspends.
	StopPathSuspend
	// StopPathDestroy: a session is destroyed.
	StopPathDestroy
	// StopPathHostDestroy: a host is destroyed with sessions on it (EC2).
	StopPathHostDestroy
	// StopPathWorkerReplacement: a stopped worker is restaged: resume repair
	// stages the profile again over the home the stopped worker left.
	StopPathWorkerReplacement
)

// StopPathAll is StopPath::ALL.
var StopPathAll = [7]StopPath{
	StopPathPark,
	StopPathInPlaceMove,
	StopPathClose,
	StopPathSuspend,
	StopPathDestroy,
	StopPathHostDestroy,
	StopPathWorkerReplacement,
}

// CallsHarvest: whether the code behind this path asks HarvestDecision before
// it removes or overwrites the staged home. The model reads this table; the
// call sites it mirrors are `harvest_parked_login` in
// `mj-controller/.../subagent_park.rs` and `capture_retired_login` in
// `mj-worker/.../reload_commit.rs`.
func (p StopPath) CallsHarvest() bool {
	return p == StopPathPark || p == StopPathInPlaceMove
}

// ProfileState is whether the session's profile is still configured.
type ProfileState int

const (
	ProfileStateMissing ProfileState = iota
	ProfileStatePresent
)

// CopyReading is what a staged home's copy was found to be.
//
//sumtype:decl
type CopyReading interface {
	isCopyReading()
}

// CopyReadingAbsent: no readable regular file.
type CopyReadingAbsent struct{}

// CopyReadingPresent: a file, and whether it is a grant the profile could
// use.
type CopyReadingPresent struct{ Harvestable bool }

func (CopyReadingAbsent) isCopyReading()  {}
func (CopyReadingPresent) isCopyReading() {}

// HarvestFacts is everything HarvestDecision reads about one stopped
// session.
type HarvestFacts struct {
	Kind    HarnessKind
	Custody Custody
	// StagedHomeOwned: the staged home exists and belongs to this session (a
	// remote probe failing closed answers false).
	StagedHomeOwned bool
	// OwnershipProfile is the profile `ownership.json` names, when the file
	// exists.
	OwnershipProfile *string
	// ExpectedProfile is the profile the session was staged for.
	ExpectedProfile string
	Profile         ProfileState
	// StagedIsProfileFile: the staged login file is the profile's own file.
	StagedIsProfileFile bool
	// WriterGone: the process that wrote the copy has exited.
	WriterGone bool
	// ReloadCommitPending: the worker's `pending-reload.json` exists: its
	// home may be half replaced, so its login and `ownership.json` can name
	// different profiles. Park and the in-place Move capture hold the worker
	// at a barrier or inside the reload, where this cannot be; a stop path
	// that reaches a crashed worker must read it.
	ReloadCommitPending bool
	Copy                CopyReading
}

// Harvest is HarvestDecision's answer.
//
//sumtype:decl
type Harvest interface {
	isHarvest()
}

// HarvestAdopt: adopt the copy into the profile (newest wins there).
type HarvestAdopt struct{}

// HarvestSkip: leave the copy.
type HarvestSkip struct{ Reason SkipReason }

func (HarvestAdopt) isHarvest() {}
func (HarvestSkip) isHarvest()  {}

// SkipReason is why a harvest skips.
//
//sumtype:decl
type SkipReason interface {
	isSkipReason()
}

type SkipReasonNoStagedHome struct{}
type SkipReasonHarnessCopiesNothing struct{}
type SkipReasonProfileGone struct{}
type SkipReasonCustodyHoldsNoCopy struct{ Custody Custody }
type SkipReasonOwnershipNamesAnotherProfile struct{}
type SkipReasonStagedHomeIsTheProfile struct{}
type SkipReasonWriterStillRunning struct{}
type SkipReasonReloadCommitPending struct{}
type SkipReasonNoCopy struct{}
type SkipReasonNotHarvestable struct{}

func (SkipReasonNoStagedHome) isSkipReason()                 {}
func (SkipReasonHarnessCopiesNothing) isSkipReason()         {}
func (SkipReasonProfileGone) isSkipReason()                  {}
func (SkipReasonCustodyHoldsNoCopy) isSkipReason()           {}
func (SkipReasonOwnershipNamesAnotherProfile) isSkipReason() {}
func (SkipReasonStagedHomeIsTheProfile) isSkipReason()       {}
func (SkipReasonWriterStillRunning) isSkipReason()           {}
func (SkipReasonReloadCommitPending) isSkipReason()          {}
func (SkipReasonNoCopy) isSkipReason()                       {}
func (SkipReasonNotHarvestable) isSkipReason()               {}

// HarvestSkipBeforeRead: the reasons to skip that need no read of the staged
// home. A caller that would otherwise read the home over SSH asks this
// first. Nil means go on.
func HarvestSkipBeforeRead(facts *HarvestFacts) SkipReason {
	if !facts.StagedHomeOwned {
		return SkipReasonNoStagedHome{}
	}
	if _, ok := CopiedLoginRelativePath(facts.Kind); !ok {
		return SkipReasonHarnessCopiesNothing{}
	}
	if facts.Profile == ProfileStateMissing {
		return SkipReasonProfileGone{}
	}
	if !facts.Custody.HoldsPullableCopy() {
		return SkipReasonCustodyHoldsNoCopy{Custody: facts.Custody}
	}
	if facts.StagedIsProfileFile {
		return SkipReasonStagedHomeIsTheProfile{}
	}
	return nil
}

// HarvestSkipBeforeCopy: the reasons to skip that need no look at the copy.
// A caller asks this before it reads or validates the login file: a home
// staged for another profile, or half replaced by a reload, has a login that
// is not this profile's to judge, and reading it can fail for reasons that
// do not matter. Nil means go on.
func HarvestSkipBeforeCopy(facts *HarvestFacts) SkipReason {
	if skip := HarvestSkipBeforeRead(facts); skip != nil {
		return skip
	}
	if facts.OwnershipProfile != nil && *facts.OwnershipProfile != facts.ExpectedProfile {
		return SkipReasonOwnershipNamesAnotherProfile{}
	}
	if !facts.WriterGone {
		return SkipReasonWriterStillRunning{}
	}
	if facts.ReloadCommitPending {
		return SkipReasonReloadCommitPending{}
	}
	return nil
}

// HarvestDecision: whether the copy in a stopped session's home is pulled
// into the profile.
//
// The copy may be read only after the process that wrote it is gone, and
// only from a home that was staged for this profile: ownership naming
// another profile means a Move's files are mid-flight.
func HarvestDecision(facts *HarvestFacts) Harvest {
	if skip := HarvestSkipBeforeCopy(facts); skip != nil {
		return HarvestSkip{Reason: skip}
	}
	switch copied := facts.Copy.(type) {
	case CopyReadingAbsent:
		return HarvestSkip{Reason: SkipReasonNoCopy{}}
	case CopyReadingPresent:
		if !copied.Harvestable {
			return HarvestSkip{Reason: SkipReasonNotHarvestable{}}
		}
		return HarvestAdopt{}
	}
	panic("unclassified copy reading")
}

// ---- The retired-login plan --------------------------------------------

// ReceiptIdentity is the identity a worker's receipt carries.
type ReceiptIdentity struct {
	OperationID string
	ProfileID   string
	Harness     HarnessKind
	StoreID     string
}

// Authorize: the daemon's own durable record authorizes a receipt, never the
// worker's word: a worker-supplied identity cannot pick the profile it lands
// in. Nil when no record matches.
func Authorize(receipt *ReceiptIdentity, pending []PendingRetiredLogin) *PendingRetiredLogin {
	for index := range pending {
		row := &pending[index]
		if row.OperationID == receipt.OperationID &&
			row.SourceProfileID == receipt.ProfileID &&
			row.HarnessKind == receipt.Harness &&
			row.StoreID == receipt.StoreID {
			return row
		}
	}
	return nil
}

// SourceProfile is the source profile of an authorized receipt, as the
// daemon finds it now.
type SourceProfile int

const (
	SourceProfileMissing SourceProfile = iota
	SourceProfileHarnessDiffers
	SourceProfilePresent
)

// ReceiptPlan is what the daemon does with one receipt the worker listed.
type ReceiptPlan int

const (
	// ReceiptPlanRefuse: not in the daemon's records: leave it, report a
	// failure.
	ReceiptPlanRefuse ReceiptPlan = iota
	// ReceiptPlanAdopt: adopt into the profile, then acknowledge, then clear
	// the row.
	ReceiptPlanAdopt
	// ReceiptPlanDiscardWithoutAdopting: the profile is gone: nothing to
	// adopt, acknowledge and clear.
	ReceiptPlanDiscardWithoutAdopting
	// ReceiptPlanRetain: leave the receipt and the row for a retry, report a
	// failure.
	ReceiptPlanRetain
)

// ReceiptPlanOf is `receipt_plan`.
func ReceiptPlanOf(authorized bool, source SourceProfile) ReceiptPlan {
	if !authorized {
		return ReceiptPlanRefuse
	}
	switch source {
	case SourceProfileMissing:
		return ReceiptPlanDiscardWithoutAdopting
	case SourceProfileHarnessDiffers:
		return ReceiptPlanRetain
	case SourceProfilePresent:
		return ReceiptPlanAdopt
	}
	panic("unclassified source profile")
}

// ScanEnd is how a scan of the worker's receipts ended.
type ScanEnd struct {
	// Deferred: the worker could not list (a reload is still committing), or
	// has no receipt call at all.
	Deferred bool
	// RpcFailed: an acknowledgement failed, so what the worker still holds is
	// unknown.
	RpcFailed bool
}

// ProvesAbsence: a row whose receipt never appeared may be pruned only after
// a scan that could have listed every receipt.
func (s ScanEnd) ProvesAbsence() bool { return !s.Deferred && !s.RpcFailed }

// PageAdvances: a paged listing makes progress or fails: the cursor moves
// forward when there is more. cursor and last are nil for Rust's None.
func PageAdvances(cursor, last *string, hasMore bool) bool {
	return !hasMore || (last != nil && (cursor == nil || *last > *cursor))
}

// Restore is what the worker's recovery does with the retired receipt when
// it replays a committed reload over the staged home.
//
//sumtype:decl
type Restore interface {
	isRestore()
}

// RestoreWrite: write the receipt's login (copy form) into the destination.
type RestoreWrite struct{}

// RestoreKeep: leave the destination.
type RestoreKeep struct{ Reason KeepReason }

func (RestoreWrite) isRestore() {}
func (RestoreKeep) isRestore()  {}

// KeepReason is why a restore keeps the destination.
type KeepReason int

const (
	KeepReasonDestinationSharesTheProfileLogin KeepReason = iota
	KeepReasonNoReceipt
	KeepReasonOtherProfileOrHarness
	KeepReasonDestinationIsALink
	KeepReasonDestinationNotARegularFile
	KeepReasonDestinationHoldsTheSameCopy
	KeepReasonDestinationIsNewer
)

// Destination is the destination's login after the overlay.
//
//sumtype:decl
type Destination interface {
	isDestination()
}

type DestinationAbsent struct{}

// DestinationLink: a link on the path to the login file.
type DestinationLink struct{}

type DestinationNotARegularFile struct{}

type DestinationRegular struct{ Bytes []byte }

func (DestinationAbsent) isDestination()          {}
func (DestinationLink) isDestination()            {}
func (DestinationNotARegularFile) isDestination() {}
func (DestinationRegular) isDestination()         {}

// RestoreFacts are the facts for RestorePlanOf.
type RestoreFacts struct {
	SharesProfileLogin bool
	// Receipt is the receipt's bytes; HasReceipt distinguishes Rust's None
	// from an empty receipt.
	Receipt               []byte
	HasReceipt            bool
	SameProfileAndHarness bool
	Destination           Destination
	Kind                  HarnessKind
}

// RestoreGate: the reasons to keep that need no look at the destination. A
// caller asks this before it reads anything there: a destination that cannot
// be read must not fail a reload the identity already settles. The second
// result is false when none applies.
func RestoreGate(sharesProfileLogin, hasReceipt, sameProfileAndHarness bool) (KeepReason, bool) {
	switch {
	case sharesProfileLogin:
		return KeepReasonDestinationSharesTheProfileLogin, true
	case !hasReceipt:
		return KeepReasonNoReceipt, true
	case !sameProfileAndHarness:
		return KeepReasonOtherProfileOrHarness, true
	}
	return 0, false
}

// RestorePlanOf: restoration never replaces a newer destination, never
// writes through a link, and keeps an unequal login of equal freshness out
// of the way no longer than needed: equal freshness with different bytes is
// replaced.
func RestorePlanOf(facts *RestoreFacts) Restore {
	if keep, ok := RestoreGate(facts.SharesProfileLogin, facts.HasReceipt, facts.SameProfileAndHarness); ok {
		return RestoreKeep{Reason: keep}
	}
	receipt := facts.Receipt
	switch destination := facts.Destination.(type) {
	case DestinationLink:
		return RestoreKeep{Reason: KeepReasonDestinationIsALink}
	case DestinationNotARegularFile:
		return RestoreKeep{Reason: KeepReasonDestinationNotARegularFile}
	case DestinationAbsent:
		return RestoreWrite{}
	case DestinationRegular:
		current := destination.Bytes
		copied := CredentialCopyForHarness(facts.Kind, receipt)
		if string(copied) == string(current) {
			return RestoreKeep{Reason: KeepReasonDestinationHoldsTheSameCopy}
		}
		currentSnapshot := CredentialSnapshotOf(facts.Kind, current)
		receiptSnapshot := CredentialSnapshotOf(facts.Kind, receipt)
		if Reconcile(&currentSnapshot, &receiptSnapshot) == SyncActionPush {
			return RestoreKeep{Reason: KeepReasonDestinationIsNewer}
		}
		return RestoreWrite{}
	}
	panic("unclassified destination")
}

// Ack is what the worker does with an acknowledgement of a receipt.
type Ack int

const (
	// AckRefuseReloadCommitting: a reload is still committing: the receipt is
	// not final.
	AckRefuseReloadCommitting Ack = iota
	// AckRefuseChanged: the receipt changed after the daemon read it: refuse,
	// keep it.
	AckRefuseChanged
	AckDelete
	// AckAlreadyGone: already gone: acknowledging again is harmless.
	AckAlreadyGone
)

// Held is what the worker holds under a receipt's id.
//
//sumtype:decl
type Held interface {
	isHeld()
}

type HeldNothing struct{}

// HeldNoLogin: a receipt that carries no login (a capture that found none).
type HeldNoLogin struct{}

// HeldLogin: a receipt with a login, by fingerprint.
type HeldLogin struct{ Fingerprint string }

func (HeldNothing) isHeld() {}
func (HeldNoLogin) isHeld() {}
func (HeldLogin) isHeld()   {}

// AckPlanOf is `ack_plan`.
func AckPlanOf(walPending bool, held Held, expected string) Ack {
	if walPending {
		return AckRefuseReloadCommitting
	}
	switch held := held.(type) {
	case HeldNothing:
		return AckAlreadyGone
	case HeldNoLogin:
		return AckDelete
	case HeldLogin:
		if held.Fingerprint == expected {
			return AckDelete
		}
		return AckRefuseChanged
	}
	panic("unclassified held receipt")
}

// ---- Is the profile signed in with a login file? ------------------------

// CustodyLoginFile is what reading a profile's login file found.
//
//sumtype:decl
type CustodyLoginFile interface {
	isCustodyLoginFile()
}

type CustodyLoginFileAbsent struct{}
type CustodyLoginFileUnreadable struct{}

// CustodyLoginFilePresent: AuthMode is nil when the file names none.
type CustodyLoginFilePresent struct{ AuthMode *string }

func (CustodyLoginFileAbsent) isCustodyLoginFile()     {}
func (CustodyLoginFileUnreadable) isCustodyLoginFile() {}
func (CustodyLoginFilePresent) isCustodyLoginFile()    {}

// CodexLoginFromFile: how a Codex profile that talks to OpenAI itself signs
// in. A missing file leaves the target free to supply credentials; an
// unreadable or unrecognized one still protects a possible ChatGPT login
// from inherited API credentials. The second result is false for Rust's
// None.
func CodexLoginFromFile(file CustodyLoginFile) (CodexLogin, bool) {
	switch file := file.(type) {
	case CustodyLoginFileAbsent:
		return 0, false
	case CustodyLoginFileUnreadable:
		return CodexLoginChatGpt, true
	case CustodyLoginFilePresent:
		if file.AuthMode != nil && *file.AuthMode == "apikey" {
			return CodexLoginApiKey, true
		}
		return CodexLoginChatGpt, true
	}
	panic("unclassified login file")
}

// NativeLoginMissing: a profile that signs in with a login file has none to
// launch with: the file is absent and no key in the environment stands in for
// it.
func NativeLoginMissing(custody Custody, filePresent, suppliesKey bool) bool {
	return custody.HoldsPullableCopy() && !filePresent && !suppliesKey
}
