// Port of mj-core/src/credentials/delivery_machine.rs.
//
// The decisions that deliver a profile's login to its sessions, judge a
// refused login, and hand an authentication-failed turn's retry to its
// worker. All are pure: production gathers the facts once, asks, and acts on
// the answer, and the model in delivery_machine/model.rs asks the same
// functions under every ordering of renewals, crashes and lost replies.
//
//   - LoginStepOf: one step of a session's login reconciliation, after each
//     reply (what the loop in `reconcile_credentials_observed` decides).
//   - RefusalVerdict: whether the provider refused the profile's current
//     login, or only a token that was already replaced. A refusal needs a
//     reading taken under the native login lock.
//   - RetryOwner: whether the worker submits the retry of an
//     authentication-failed turn now. The worker owns that fact; the daemon
//     only reads what the worker publishes (holdVerdict).
//   - TargetAdmissionOf: whether a sync may use a session's connection now.
//     One answer for the session, its profile ownership and the published
//     target list, and for the reason a session is skipped.

package core

// SessionCopyAction: which way a session's copy and the profile's login
// converge. desired is the profile's login as the session may hold it.
//
// A harness whose copies omit the refresh token never lets a copy replace the
// profile unless it is strictly newer (it carries its own login): a copy that
// merely expires later has no refresh token to adopt. Otherwise the session
// is pushed whenever it differs from desired, so a copy staged before that
// rule, which still holds the refresh token, converges at the same expiry.
func SessionCopyAction(kind HarnessKind, canonical, desired, session *CredentialSnapshot) SyncAction {
	action := Reconcile(canonical, session)
	if !kind.CopiesOmitRefreshToken() || action == SyncActionPull {
		return action
	}
	if !canonical.Present {
		return action
	}
	if !session.Present {
		return SyncActionPush
	}
	if session.Fingerprint == desired.Fingerprint ||
		(canonical.FreshnessEpochMs == nil && session.FreshnessEpochMs == nil) {
		return SyncActionNone
	}
	return SyncActionPush
}

// DesiredLogin is what the session should hold for the profile login bytes
// (read as canonical): the login as the harness may hold it. For Claude that
// omits the refresh token, so the copy can never spend the grant the daemon
// alone refreshes (#1490). Returns the bytes and their snapshot.
func DesiredLogin(kind HarnessKind, canonical *CredentialSnapshot, bytes []byte) ([]byte, CredentialSnapshot) {
	var desiredBytes []byte
	if kind.CopiesOmitRefreshToken() {
		desiredBytes = append([]byte(nil), CredentialCopyForHarness(kind, bytes)...)
	} else {
		desiredBytes = append([]byte(nil), bytes...)
	}
	desired := CredentialSnapshotAbsent()
	if canonical.Present {
		desired = CredentialSnapshotOf(kind, desiredBytes)
	}
	return desiredBytes, desired
}

// LoginView is what a login step knows about the profile and the session.
type LoginView struct {
	Kind HarnessKind
	// Canonical is the profile's login as the pass last read it.
	Canonical *CredentialSnapshot
	// Desired is DesiredLogin of that reading.
	Desired *CredentialSnapshot
	// Session is what the session's worker reported holding.
	Session *CredentialSnapshot
	// Unchanged: no snapshot has changed since the pass began.
	Unchanged bool
}

// LoginReply is the worker's answer to the request a step sent, or the first
// look.
//
//sumtype:decl
type LoginReply interface {
	isLoginReply()
}

// LoginReplyObserved: the session's snapshot is in hand and nothing has been
// sent.
type LoginReplyObserved struct{}

// LoginReplyInstalled: `InstallCredentials` returned the snapshot the worker
// retained.
type LoginReplyInstalled struct{ Snapshot *CredentialSnapshot }

// LoginReplyReceived: `ReadCredentials` returned the session's copy.
type LoginReplyReceived struct {
	Incoming          *CredentialSnapshot
	HoldsRefreshToken bool
}

// LoginReplyAdopted: the profile's owner decided on the received copy.
type LoginReplyAdopted struct {
	Incoming  *CredentialSnapshot
	Installed bool
	// Retained is what the profile retains now.
	Retained *CredentialSnapshot
}

func (LoginReplyObserved) isLoginReply()  {}
func (LoginReplyInstalled) isLoginReply() {}
func (LoginReplyReceived) isLoginReply()  {}
func (LoginReplyAdopted) isLoginReply()   {}

// LoginStep is what a login reconciliation does next.
//
//sumtype:decl
type LoginStep interface {
	isLoginStep()
}

// LoginStepPush: ask the worker to install desired.
type LoginStepPush struct{}

// LoginStepPull: ask the worker for its copy.
type LoginStepPull struct{}

// LoginStepAdopt: offer the received copy to the profile's owner.
type LoginStepAdopt struct{}

// LoginStepReread: a destination retained a different generation: read the
// profile again and decide against Session. Pulled says the copy was
// adopted.
type LoginStepReread struct {
	Session CredentialSnapshot
	Pulled  bool
}

// LoginStepDone ends the reconciliation.
type LoginStepDone struct{ End LoginEnd }

func (LoginStepPush) isLoginStep()   {}
func (LoginStepPull) isLoginStep()   {}
func (LoginStepAdopt) isLoginStep()  {}
func (LoginStepReread) isLoginStep() {}
func (LoginStepDone) isLoginStep()   {}

// LoginEnd is how a login reconciliation ended.
//
//sumtype:decl
type LoginEnd interface {
	isLoginEnd()
}

// LoginEndInSync: the copies agree or nothing can be decided. Unchanged says
// the very login this pass read is the one the session holds, which is what
// lets a failed turn's token be judged; Unordered says neither copy reports a
// freshness, so both are left alone.
type LoginEndInSync struct {
	Unchanged bool
	Unordered bool
}

// LoginEndPushed: the worker retained the pushed login.
type LoginEndPushed struct{}

// LoginEndPushMismatch: the worker retained something else that is not newer
// than the profile.
type LoginEndPushMismatch struct{}

// LoginEndCopyIgnored: the session's copy has no refresh token and can never
// become the profile's login.
type LoginEndCopyIgnored struct{}

// LoginEndPulled: the session's copy became the profile's login.
type LoginEndPulled struct{}

// LoginEndNoProgress: the profile retained its login and nothing observed
// changed.
type LoginEndNoProgress struct{}

func (LoginEndInSync) isLoginEnd()       {}
func (LoginEndPushed) isLoginEnd()       {}
func (LoginEndPushMismatch) isLoginEnd() {}
func (LoginEndCopyIgnored) isLoginEnd()  {}
func (LoginEndPulled) isLoginEnd()       {}
func (LoginEndNoProgress) isLoginEnd()   {}

// LoginStepOf is `login_step`: the one decision made after every reply in a
// session's login reconciliation. The caller sends what the step asks for,
// then asks again with the reply.
func LoginStepOf(view *LoginView, reply LoginReply) LoginStep {
	kind, canonical, desired, session := view.Kind, view.Canonical, view.Desired, view.Session
	switch reply := reply.(type) {
	case LoginReplyObserved:
		switch SessionCopyAction(kind, canonical, desired, session) {
		case SyncActionNone:
			return LoginStepDone{End: LoginEndInSync{
				// Only this original, identical snapshot can identify the
				// login the failing session held. A concurrent refresh is not
				// evidence that the newly observed login was refused. A copy
				// without the refresh token holds the same login.
				Unchanged: view.Unchanged &&
					canonical.Present &&
					session.Present &&
					session.Fingerprint == desired.Fingerprint,
				// Undated copies that differ and cannot be ordered. The copy
				// the session should hold is the desired one, so a session
				// holding exactly it agrees with the profile.
				Unordered: canonical.Present &&
					session.Present &&
					desired.Fingerprint != session.Fingerprint &&
					canonical.FreshnessEpochMs == nil &&
					session.FreshnessEpochMs == nil,
			}}
		case SyncActionPush:
			return LoginStepPush{}
		case SyncActionPull:
			return LoginStepPull{}
		}
		panic("unclassified sync action")
	case LoginReplyInstalled:
		installed := reply.Snapshot
		if installed.Present && installed.Fingerprint == desired.Fingerprint {
			return LoginStepDone{End: LoginEndPushed{}}
		} else if SessionCopyAction(kind, canonical, desired, installed) != SyncActionPull {
			return LoginStepDone{End: LoginEndPushMismatch{}}
		}
		return LoginStepReread{Session: *installed, Pulled: false}
	case LoginReplyReceived:
		// A copy without the refresh token cannot become the profile's
		// login, however late it expires, nor bring back a login the host no
		// longer has (a logout).
		if kind.CopiesOmitRefreshToken() && !reply.HoldsRefreshToken {
			return LoginStepDone{End: LoginEndCopyIgnored{}}
		}
		return LoginStepAdopt{}
	case LoginReplyAdopted:
		if reply.Installed {
			if kind.CopiesOmitRefreshToken() {
				// The adopted login still sits in the session with its
				// refresh token: reread the profile and push the copy
				// without it back.
				return LoginStepReread{Session: *session, Pulled: true}
			}
			return LoginStepDone{End: LoginEndPulled{}}
		} else if !reply.Retained.Equal(*canonical) || !reply.Incoming.Equal(*session) {
			return LoginStepReread{Session: *reply.Incoming, Pulled: false}
		}
		return LoginStepDone{End: LoginEndNoProgress{}}
	}
	panic("unclassified login reply")
}

// RefusalEvidence is what the pass's reading of a rejected login says about
// the one it rejected.
type RefusalEvidence struct {
	// Failed is the hash of the access token the failed turn used.
	Failed *string
	// LoginToken is the hash of the access token of the login being delivered
	// to the session.
	LoginToken *string
	// LoginUnderLock: that login was read while holding the native login
	// lock.
	LoginUnderLock bool
	// Pinned is the pass's own reading, taken after this failure, when the
	// pass was triggered by this session.
	Pinned *PinnedReading
}

// PinnedReading is the pass's own reading of the login.
type PinnedReading struct {
	UnderLock bool
	// SameBytes: it holds the same bytes as the login being delivered.
	SameBytes bool
}

// LockedEvidence is the login token a refusal may be judged against, or nil
// when the reading is not evidence. A renewal holds the native lock for its
// whole exchange, so a plain read can return the login being replaced and
// make the old token look current. The newest reading itself was read under
// the lock, or this pass's pinned reading was and holds the same bytes. The
// pinned reading was taken after this failure, so evidence from an earlier
// failure's pass can never count.
func LockedEvidence(evidence *RefusalEvidence) *string {
	pinned := evidence.Pinned
	if pinned == nil || !(evidence.LoginUnderLock || (pinned.UnderLock && pinned.SameBytes)) {
		return nil
	}
	return evidence.LoginToken
}

// RefusalVerdict: whether the failed token is still the profile's current
// one. Refused only on locked evidence about the same token; unknown
// otherwise.
func RefusalVerdict(evidence *RefusalEvidence) AuthenticationVerdict {
	return ClassifyAuthenticationFailure(evidence.Failed, LockedEvidence(evidence))
}

// IntentFacts is what the worker's journal says about the turn that
// completed last.
type IntentFacts struct {
	// Claude: the harness is Claude, the only one whose retry the worker
	// owns.
	Claude bool
	// WithdrawnByState: the work waits on a person (assessment questions, a
	// paused or budget-limited goal) or the session is ending (a close
	// barrier).
	WithdrawnByState bool
	// Completion is the last completed turn, if the worker holds a receipt
	// for it.
	Completion *CompletionFacts
}

// CompletionFacts is what the worker holds about one completed turn.
type CompletionFacts struct {
	// TerminalOrdinal is the turn's terminal ordinal.
	TerminalOrdinal *uint64
	// AcceptedOrdinal is the ordinal at which the failed prompt was accepted.
	AcceptedOrdinal uint64
	// WithdrawnOrdinal is the newest event after which continuation was
	// withdrawn.
	WithdrawnOrdinal *uint64
	// LatestPromptAcceptedOrdinal is the newest prompt the worker accepted.
	LatestPromptAcceptedOrdinal *uint64
	// LastHarnessTurnStartedOrdinal is the newest turn the harness started on
	// its own.
	LastHarnessTurnStartedOrdinal *uint64
	// AuthFailureToken is the access-token hash the turn failed on, when it
	// failed with an authentication failure that names one.
	AuthFailureToken *string
}

// RetryIntentRecord is Rust's `(u64, &str)`: the failed turn's terminal
// ordinal and the access token it was rejected on.
type RetryIntentRecord struct {
	Ordinal  uint64
	Rejected string
}

// RetryIntentOf is `retry_intent`: the durable intent: what the worker still
// owes, whether or not it can submit this instant. A cancellation, a control
// command or a context command at or after the failed prompt, a newer prompt,
// or a turn the harness started since all end it; a withdrawal before the
// failed prompt, such as a spawn's model configure, does not. Terms that
// clear by themselves belong to the submit gate, never here, so a child
// holding on this intent must not look busy. Nil when the worker owes none.
func RetryIntentOf(facts *IntentFacts) *RetryIntentRecord {
	if !facts.Claude || facts.WithdrawnByState {
		return nil
	}
	completion := facts.Completion
	if completion == nil || completion.TerminalOrdinal == nil {
		return nil
	}
	ordinal := *completion.TerminalOrdinal
	if (completion.WithdrawnOrdinal != nil && *completion.WithdrawnOrdinal >= completion.AcceptedOrdinal) ||
		(completion.LatestPromptAcceptedOrdinal != nil && *completion.LatestPromptAcceptedOrdinal > completion.AcceptedOrdinal) ||
		(completion.LastHarnessTurnStartedOrdinal != nil && *completion.LastHarnessTurnStartedOrdinal > ordinal) {
		return nil
	}
	if completion.AuthFailureToken == nil {
		return nil
	}
	return &RetryIntentRecord{Ordinal: ordinal, Rejected: *completion.AuthFailureToken}
}

// RetryFacts is what the worker knows about the retry of its failed turn.
type RetryFacts struct {
	// Intent is the durable intent: the failed turn's terminal ordinal and
	// the access token it was rejected on. Nil when the worker owes no retry.
	Intent *RetryIntentRecord
	// Expected is the turn the caller learned of.
	Expected uint64
	// Held is the login the worker holds now.
	Held string
	// GateOpen: nothing delays a submit now (a checkpoint, a tool in
	// flight).
	GateOpen bool
}

// RetryDecision is what RetryOwner decides.
type RetryDecision int

const (
	RetryDecisionSubmit RetryDecision = iota
	// RetryDecisionNoIntent: the worker owes no retry: it was withdrawn, or
	// the work moved on.
	RetryDecisionNoIntent
	// RetryDecisionOtherTurn: the intent belongs to another turn.
	RetryDecisionOtherTurn
	// RetryDecisionSameLogin: the worker still holds the login the turn was
	// rejected on.
	RetryDecisionSameLogin
	// RetryDecisionGate: the submit gate is closed; the intent stays.
	RetryDecisionGate
)

// RetryOwner: the worker is the only owner of an authentication-failed
// turn's retry: it retries exactly once, on a login other than the rejected
// one, whichever order the failure and the install arrive in.
func RetryOwner(facts *RetryFacts) RetryDecision {
	if facts.Intent == nil {
		return RetryDecisionNoIntent
	}
	intent := facts.Intent
	if intent.Ordinal != facts.Expected {
		return RetryDecisionOtherTurn
	} else if intent.Rejected == facts.Held {
		return RetryDecisionSameLogin
	} else if !facts.GateOpen {
		return RetryDecisionGate
	}
	return RetryDecisionSubmit
}

// holdFacts is what the daemon knows of a failed turn when a parent asks
// whether the child may be released. The worker's published view, the
// delivery state and the reconciliation's conclusion all come from the one
// registry.
type holdFacts struct {
	// failed is the hash of the token the turn failed on.
	failed     *string
	conclusion loginConclusion
	// delivery is nil for Rust's None.
	delivery LoginDeliveryState
	// view is the worker's latest publication; nil before it has published
	// since it connected.
	view *viewFacts
	// actorConnected: the session's actor is connected, so a first
	// publication is coming.
	actorConnected bool
	// causeOrdinal is the failed turn's ordinal.
	causeOrdinal uint64
	// current is the profile's login now.
	current LoginFingerprint
}

type viewFacts struct {
	observedThrough uint64
	// sameProfile: the view is under the failed turn's profile.
	sameProfile bool
	held        *string
	retryIntent *string
}

// StagedLoginVerdict: whether a staged login the provider refused is still
// the profile's.
func StagedLoginVerdict(staged LoginFingerprint, current LoginFingerprint) LoginFailureVerdict {
	switch {
	case current == nil:
		return LoginFailureVerdictUnrefused{Reason: "the current profile login could not be identified"}
	case current == staged:
		return LoginFailureVerdictRefused{}
	}
	return LoginFailureVerdictRenewed{}
}

// holdVerdict is the one verdict on a failed turn. No evidence for the
// session is unknown, never a hold. The daemon never recomputes the worker's
// retry: it reads the intent the worker published.
func holdVerdict(facts *holdFacts) LoginFailureVerdict {
	if _, pending := facts.delivery.(LoginDeliveryStatePending); pending {
		return LoginFailureVerdictDeciding{}
	}
	// A view that predates the failed turn cannot say whether the worker owes
	// its retry, and a connected actor that has published nothing since it
	// connected will. The first publication follows without any worker
	// action. A publication that carries no login, or one under another
	// profile (the session moved after the failure), is still a publication:
	// it resolves below, never here.
	if facts.view == nil {
		if facts.actorConnected {
			return LoginFailureVerdictDeciding{}
		}
	} else if facts.view.observedThrough < facts.causeOrdinal {
		return LoginFailureVerdictDeciding{}
	}
	// Only a view under the failed turn's profile speaks for its retry.
	var observed *viewFacts
	if facts.view != nil && facts.view.sameProfile {
		observed = facts.view
	}
	if facts.conclusion == nil {
		return LoginFailureVerdictDeciding{}
	}
	renewed := func() LoginFailureVerdict {
		if facts.failed == nil {
			return LoginFailureVerdictRenewed{}
		}
		failed := *facts.failed
		if observed == nil || observed.retryIntent == nil || *observed.retryIntent != failed {
			return LoginFailureVerdictRenewed{}
		}
		// The delivery is no longer pending. Either the worker holds a login
		// other than the rejected one and will submit, or the delivery ended
		// without delivering and nothing else ends this.
		if observed.held != nil && *observed.held != failed {
			return LoginFailureVerdictRetryOwed{}
		}
		reason := "no delivery of the renewed login to the worker is recorded"
		if concluded, ok := facts.delivery.(LoginDeliveryStateConcluded); ok {
			reason = "the renewed login was not delivered to the worker: " + concluded.Reason
		}
		return LoginFailureVerdictUnrefused{Reason: reason}
	}
	if facts.failed != nil {
		if token, ok := facts.current.(LoginFingerprintAccessToken); ok && *facts.failed != token.Value {
			return renewed()
		}
	}
	var verdict LoginFailureVerdict
	if refused, ok := facts.conclusion.(loginConclusionRefused); ok {
		verdict = StagedLoginVerdict(refused.identity, facts.current)
	} else {
		verdict = facts.conclusion.verdict()
	}
	if _, ok := verdict.(LoginFailureVerdictRenewed); ok {
		return renewed()
	}
	return verdict
}

// Stamped is a session's target and the publication generation at which it
// took its present value. A target that is the same value at a later
// generation (it left and came back) is not the same target.
type Stamped[T any] struct {
	Target     *T
	Generation uint64
}

// CurrentTargetKind says which CurrentTarget a value is.
type CurrentTargetKind int

const (
	// CurrentTargetKindUnknown: no publication has been consumed (a pass run
	// without a coordinator).
	CurrentTargetKindUnknown CurrentTargetKind = iota
	// CurrentTargetKindNotTarget: the session is not in the consumed
	// publication.
	CurrentTargetKindNotTarget
	// CurrentTargetKindTarget: the session's target is Target.
	CurrentTargetKindTarget
)

// CurrentTarget is the session's target as the coordinator last consumed it.
// Target is meaningful only for CurrentTargetKindTarget.
type CurrentTarget[T any] struct {
	Kind   CurrentTargetKind
	Target Stamped[T]
}

// DeliveryChange is what changes a session's delivery entry.
type DeliveryChange int

const (
	// DeliveryChangeRegister: a pass registers the delivery it is about to
	// make, or settles it because it has no login to deliver. It replaces
	// what the session had, including the entry of a profile the session has
	// left.
	DeliveryChangeRegister DeliveryChange = iota
	// DeliveryChangeConclude: a pass records what became of its own
	// delivery.
	DeliveryChangeConclude
)

// EntryUpdate is whether a delivery entry is replaced.
type EntryUpdate int

const (
	EntryUpdateReplace EntryUpdate = iota
	EntryUpdateKeep
)

// DeliveryEntryUpdate: whether a pass changes a session's delivery entry.
// Passes run at once and a pass can hold a target the session has since
// left, so the entry belongs to whoever the one consumed publication says
// the session is with. A pass registers only for the session's current
// target at its current generation, and concludes only the entry that is its
// own (same target, same generation). This is the one rule for every change
// to the entry, taken under the registry's lock. entry is nil for Rust's
// None; equal is T's PartialEq.
func DeliveryEntryUpdate[T any](
	change DeliveryChange,
	entry *Stamped[T],
	current CurrentTarget[T],
	pass Stamped[T],
	equal func(a, b *T) bool,
) EntryUpdate {
	same := func(a, b Stamped[T]) bool {
		return a.Generation == b.Generation && equal(a.Target, b.Target)
	}
	allowed := false
	switch change {
	case DeliveryChangeRegister:
		switch current.Kind {
		case CurrentTargetKindUnknown:
			allowed = true
		case CurrentTargetKindNotTarget:
			allowed = false
		case CurrentTargetKindTarget:
			allowed = same(current.Target, pass)
		}
	case DeliveryChangeConclude:
		allowed = entry != nil && same(*entry, pass)
	}
	if allowed {
		return EntryUpdateReplace
	}
	return EntryUpdateKeep
}

// RecordFacts is how a session's record reads, for the reason a session is
// skipped.
type RecordFacts int

const (
	RecordFactsPresent RecordFacts = iota
	RecordFactsAbsent
	RecordFactsOtherProfile
	RecordFactsDisconnected
	RecordFactsNotPollable
)

// TargetFacts is what is known about a session a credential sync would use.
// Every field is read from the daemon's one committed state, in one owner
// read.
type TargetFacts struct {
	Record RecordFacts
	// Closing: a close is in progress or recorded.
	Closing bool
	// WorkerOwned: a lifecycle operation owns the worker.
	WorkerOwned bool
	// Listed: the session is in the pollable set the targets were published
	// from.
	Listed bool
	// MoveChanged: the session's Move record differs from the committed one.
	MoveChanged bool
	// MoveFenced: an in-place Move holds the staged credentials.
	MoveFenced bool
	// RecordsChanged: the environment owner, an ancestor, or the
	// configuration the target was published from changed.
	RecordsChanged bool
	ProfileMissing bool
	// OwnershipCurrent: the remote staged home's ownership was observed and
	// allows this sync.
	OwnershipCurrent bool
	// Published: the target is in the published list.
	Published bool
}

// TargetFactsCurrent is a session in good standing: every check passes.
func TargetFactsCurrent() TargetFacts {
	return TargetFacts{
		Record:           RecordFactsPresent,
		Listed:           true,
		OwnershipCurrent: true,
		Published:        true,
	}
}

// Deferral is why a session is left for the next cycle.
type Deferral int

const (
	DeferralRecordAbsent Deferral = iota
	DeferralOtherProfile
	DeferralDisconnected
	DeferralNotPollable
	DeferralClosing
	DeferralWorkerOwned
	DeferralNotListed
	DeferralMoveChanged
	DeferralMoveFenced
	DeferralRecordsChanged
	DeferralProfileMissing
	DeferralOwnershipUnconfirmed
	DeferralUnpublished
	DeferralNoOwner
)

// Reason is the text the deferral is reported with.
func (d Deferral) Reason() string {
	switch d {
	case DeferralRecordAbsent:
		return "session record is absent"
	case DeferralOtherProfile:
		return "session changed profiles"
	case DeferralDisconnected:
		return "session is disconnected"
	case DeferralNotPollable:
		return "session has no pollable worker"
	case DeferralClosing:
		return "session is closing"
	case DeferralWorkerOwned:
		return "lifecycle operation owns the worker"
	case DeferralNotListed:
		return "session is not in the pollable set"
	case DeferralMoveChanged:
		return "the session's Move changed"
	case DeferralMoveFenced:
		return "an in-place Move holds the session's credentials"
	case DeferralRecordsChanged:
		return "the session's records or configuration changed"
	case DeferralProfileMissing:
		return "profile is missing"
	case DeferralOwnershipUnconfirmed:
		return "the staged home's ownership is not confirmed"
	case DeferralNoOwner:
		return "no daemon owner says the session is current"
	case DeferralUnpublished:
		return "no published credential target for this worker's staged home and route"
	}
	panic("unclassified deferral")
}

// TargetAdmission is whether a sync may use a session now: Admit, or Defer
// with a Deferral.
type TargetAdmission struct {
	// Deferral is nil when the session is admitted.
	Deferral *Deferral
}

// TargetAdmissionAdmit is `TargetAdmission::Admit`.
func TargetAdmissionAdmit() TargetAdmission { return TargetAdmission{} }

// TargetAdmissionDefer is `TargetAdmission::Defer(reason)`.
func TargetAdmissionDefer(reason Deferral) TargetAdmission {
	return TargetAdmission{Deferral: &reason}
}

// IsAdmitted is `is_admitted`.
func (a TargetAdmission) IsAdmitted() bool { return a.Deferral == nil }

// Equal compares two admissions by value, as Rust's PartialEq does.
func (a TargetAdmission) Equal(other TargetAdmission) bool {
	if a.Deferral == nil || other.Deferral == nil {
		return a.Deferral == other.Deferral
	}
	return *a.Deferral == *other.Deferral
}

// DeliverySessionAdmission: whether the session is still the one a published target
// describes. The session's own facts, and whether a lifecycle completed
// since.
func DeliverySessionAdmission(facts *TargetFacts) TargetAdmission {
	var deferral Deferral
	switch {
	case facts.Record == RecordFactsAbsent:
		deferral = DeferralRecordAbsent
	case facts.Record == RecordFactsOtherProfile:
		deferral = DeferralOtherProfile
	case facts.Record == RecordFactsDisconnected:
		deferral = DeferralDisconnected
	case facts.Record == RecordFactsNotPollable:
		deferral = DeferralNotPollable
	case facts.Closing:
		deferral = DeferralClosing
	case facts.WorkerOwned:
		deferral = DeferralWorkerOwned
	case !facts.Listed:
		deferral = DeferralNotListed
	case facts.MoveChanged:
		deferral = DeferralMoveChanged
	case facts.MoveFenced:
		deferral = DeferralMoveFenced
	case facts.RecordsChanged:
		deferral = DeferralRecordsChanged
	default:
		return TargetAdmissionAdmit()
	}
	return TargetAdmissionDefer(deferral)
}

// OwnerlessAdmission: whether a sync with no daemon owner to ask may use a
// session. It may not: nothing says the session is still the one the target
// describes, so nothing is minted or reconciled. Only an explicit test
// fixture, which says whether its sessions are current, is admitted.
// fixtureCurrent is nil for Rust's None.
func OwnerlessAdmission(fixtureCurrent *bool) TargetAdmission {
	switch {
	case fixtureCurrent == nil:
		return TargetAdmissionDefer(DeferralNoOwner)
	case *fixtureCurrent:
		return TargetAdmissionAdmit()
	}
	return TargetAdmissionDefer(DeferralNotListed)
}

// TargetAdmissionOf is `target_admission`: whether a sync may use the
// session's connection now. A job that finds the answer Defer leaves the
// session for the next cycle.
func TargetAdmissionOf(facts *TargetFacts) TargetAdmission {
	admission := DeliverySessionAdmission(facts)
	switch {
	case !admission.IsAdmitted():
		return admission
	case facts.ProfileMissing:
		return TargetAdmissionDefer(DeferralProfileMissing)
	case !facts.OwnershipCurrent:
		return TargetAdmissionDefer(DeferralOwnershipUnconfirmed)
	case !facts.Published:
		return TargetAdmissionDefer(DeferralUnpublished)
	}
	return admission
}
