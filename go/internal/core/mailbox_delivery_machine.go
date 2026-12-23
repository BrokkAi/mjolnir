// Port of mj-core/src/mailbox/delivery_machine.rs.
//
// Pure decisions for durable mailbox delivery.

package core

import (
	"fmt"
	"strings"
)

// OutboxRow holds the columns which determine whether an outbox row can
// change disposition.
type OutboxRow struct {
	Accepted          bool
	Failure           *string
	AcceptedCommandID *string
	AcceptedOrdinal   *uint64
	AttemptID         *string
	AttemptCommandID  *string
	UncertainReason   *string
}

// RowEvent is something that can happen to an outbox row.
//
//sumtype:decl
type RowEvent interface {
	isRowEvent()
}

// RowEventPeerAccepted is a direct peer acceptance, before an outbox attempt
// exists.
type RowEventPeerAccepted struct {
	CommandID string
	Ordinal   uint64
}

type RowEventAccepted struct {
	CommandID string
	Ordinal   uint64
	AttemptID string
}

type RowEventBeginAttempt struct {
	AttemptID string
	CommandID string
}

// RowEventFailed: AttemptID is Rust's Option<String>: nil for none.
type RowEventFailed struct {
	Reason    string
	AttemptID *string
}

type RowEventStartupCleanup struct {
	Reason        string
	ParentMessage bool
}

type RowEventPrune struct {
	Reason string
}

// RowEventRestore: Delivered is Rust's Option<(String, u64)>: nil for none.
type RowEventRestore struct {
	CutOrdinal uint64
	Retained   bool
	Delivered  *RowDelivered
	Discarded  bool
}

// RowDelivered is the command ID and ordinal a restore found already
// delivered.
type RowDelivered struct {
	CommandID string
	Ordinal   uint64
}

type RowEventClear struct {
	CarrierPresent         bool
	ExplicitlyAcknowledged bool
}

func (RowEventPeerAccepted) isRowEvent()   {}
func (RowEventAccepted) isRowEvent()       {}
func (RowEventBeginAttempt) isRowEvent()   {}
func (RowEventFailed) isRowEvent()         {}
func (RowEventStartupCleanup) isRowEvent() {}
func (RowEventPrune) isRowEvent()          {}
func (RowEventRestore) isRowEvent()        {}
func (RowEventClear) isRowEvent()          {}

// RowDecision is what ApplyRow decides for a row.
//
//sumtype:decl
type RowDecision interface {
	isRowDecision()
}

type RowDecisionUnchanged struct{}

type RowDecisionAccepted struct {
	CommandID string
	Ordinal   uint64
}

type RowDecisionFailed struct {
	Reason string
}

type RowDecisionDiscarded struct{}

type RowDecisionReoffer struct{}

type RowDecisionBeginAttempt struct {
	AttemptID string
	CommandID string
}

// RowDecisionUncertain: the daemon could not confirm delivery when the row
// settled. Projection observations cannot change it; a matching receipt,
// clear, or restore can.
type RowDecisionUncertain struct {
	Reason string
}

type RowDecisionPruned struct{}

func (RowDecisionUnchanged) isRowDecision()    {}
func (RowDecisionAccepted) isRowDecision()     {}
func (RowDecisionFailed) isRowDecision()       {}
func (RowDecisionDiscarded) isRowDecision()    {}
func (RowDecisionReoffer) isRowDecision()      {}
func (RowDecisionBeginAttempt) isRowDecision() {}
func (RowDecisionUncertain) isRowDecision()    {}
func (RowDecisionPruned) isRowDecision()       {}

const ClearedReason = "Discarded by /clear"

// ClearDiscards: both the projection and outbox preserve mail already
// consumed by a worker.
func ClearDiscards(carrierPresent, explicitlyAcknowledged bool) bool {
	return !carrierPresent && !explicitlyAcknowledged
}

// SettledUncertainty is reason when the row was accepted, nil otherwise.
func SettledUncertainty(accepted bool, reason *string) *string {
	if accepted {
		return reason
	}
	return nil
}

// AdvanceClearFrontier: current is Rust's Option<u64>: nil for none.
func AdvanceClearFrontier(current *uint64, ordinal uint64) bool {
	return current == nil || *current < ordinal
}

func SameIdentity(target string, original *MailboxEvent, storedWake bool, requestedTarget string, requested *MailboxEvent, requestedWake bool) bool {
	return target == requestedTarget &&
		original.Key == requested.Key &&
		mailboxBodiesEqual(original.Body, requested.Body) &&
		original.Wake == requested.Wake &&
		storedWake == requestedWake
}

// mailboxBodiesEqual is Rust's derived PartialEq on MailboxEventBody.
func mailboxBodiesEqual(left, right MailboxEventBody) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return ValueEqual(left, right)
}

// PeerEvidence is what a peer attempt proves about the mailbox route.
type PeerEvidence struct {
	Mailbox          bool
	MayHaveDelivered bool
}

// PeerEvidenceFromMailbox is `From<bool> for PeerEvidence`.
func PeerEvidenceFromMailbox(mailbox bool) PeerEvidence {
	return PeerEvidence{Mailbox: mailbox, MayHaveDelivered: mailbox}
}

// PeerClaimEvidence is the claim of a worker that reports one: Rust's
// `Option<(bool, Option<bool>)>`.
type PeerClaimEvidence struct {
	Mailbox bool
	// Evidence is nil for an older worker that cannot distinguish a refusal.
	Evidence *bool
}

// PeerEvidenceFor is peer_evidence: a claim supersedes the page; older
// workers cannot distinguish a refusal. claim is nil for no claim.
func PeerEvidenceFor(pageRoute bool, claim *PeerClaimEvidence) PeerEvidence {
	if claim == nil {
		return PeerEvidenceFromMailbox(pageRoute)
	}
	mayHaveDelivered := claim.Mailbox
	if claim.Evidence != nil {
		mayHaveDelivered = *claim.Evidence
	}
	return PeerEvidence{Mailbox: claim.Mailbox, MayHaveDelivered: mayHaveDelivered}
}

// PeerBypassesAdmission is peer_bypasses_admission.
func PeerBypassesAdmission(evidence PeerEvidence) bool {
	return evidence.Mailbox && evidence.MayHaveDelivered
}

// UnattemptedDisposition is what a row that never had an attempt becomes when
// its recipient is closed for good.
type UnattemptedDisposition uint8

const (
	UnattemptedDispositionFail UnattemptedDisposition = iota
	UnattemptedDispositionPrune
	UnattemptedDispositionKeep
)

// SettleForRecipient settles against the recipient state read in the same
// transaction as the row.
func SettleForRecipient(row *OutboxRow, disposition RecipientDisposition, unattempted UnattemptedDisposition, reason string) RowDecision {
	if row.Accepted || row.Failure != nil || row.AcceptedCommandID != nil || row.AcceptedOrdinal != nil ||
		disposition != RecipientDispositionClosedForGood {
		return RowDecisionUnchanged{}
	}
	if row.AttemptID != nil {
		return RowDecisionUncertain{Reason: reason}
	}
	switch unattempted {
	case UnattemptedDispositionFail:
		return RowDecisionFailed{Reason: reason}
	case UnattemptedDispositionPrune:
		return RowDecisionPruned{}
	case UnattemptedDispositionKeep:
		return RowDecisionUnchanged{}
	}
	panic("unclassified unattempted disposition")
}

// RequestSlot is the sender queue, which serializes peer and daemon claims
// under one lock.
type RequestSlot struct {
	Queued            bool
	PeerInFlight      bool
	PeerAccepted      bool
	DaemonClaimed     bool
	PeerMailboxRouted bool
}

type PeerClaim uint8

const (
	PeerClaimAcquire PeerClaim = iota
	PeerClaimAlreadyAccepted
	PeerClaimDaemonClaimed
	PeerClaimBusy
)

func ClaimPeer(slot RequestSlot) PeerClaim {
	switch {
	case slot.PeerAccepted:
		return PeerClaimAlreadyAccepted
	case slot.DaemonClaimed:
		return PeerClaimDaemonClaimed
	case slot.PeerInFlight:
		return PeerClaimBusy
	}
	return PeerClaimAcquire
}

// DaemonClaim is the daemon's claim on a request slot.
type DaemonClaim struct {
	Kind    DaemonClaimKind
	Mailbox bool
}

type DaemonClaimKind uint8

const (
	DaemonClaimKindRetry DaemonClaimKind = iota
	DaemonClaimKindAbsent
	DaemonClaimKindClaim
)

func ClaimDaemon(slot RequestSlot) DaemonClaim {
	switch {
	case slot.PeerInFlight:
		return DaemonClaim{Kind: DaemonClaimKindRetry}
	case slot.Queued || slot.DaemonClaimed:
		return DaemonClaim{Kind: DaemonClaimKindClaim, Mailbox: slot.PeerAccepted || slot.PeerMailboxRouted}
	}
	return DaemonClaim{Kind: DaemonClaimKindAbsent}
}

// RequestBinding: repeated IDs use their first queued content, including for
// peer preparation.
type RequestBinding uint8

const (
	RequestBindingIncoming RequestBinding = iota
	RequestBindingPreparedOriginal
	RequestBindingPrepareOriginal
)

func BindRequest(existing, incomingMatches, preparedMatches bool) RequestBinding {
	switch {
	case !existing || incomingMatches:
		return RequestBindingIncoming
	case preparedMatches:
		return RequestBindingPreparedOriginal
	}
	return RequestBindingPrepareOriginal
}

func ReclaimWithdrawnRequest(queued bool) bool {
	return queued
}

type MessageRoute uint8

const (
	MessageRouteMailbox MessageRoute = iota
	MessageRouteTurn
	MessageRouteUndecided
)

// MessageRouteFor is Rust's message_route: existing route evidence precedes
// the current worker's capabilities. mailboxSupported is Rust's Option<bool>:
// nil for unknown.
func MessageRouteFor(mailboxExists, forceMailbox, turnAccepted bool, mailboxSupported *bool) MessageRoute {
	switch {
	case mailboxExists || forceMailbox:
		return MessageRouteMailbox
	case turnAccepted:
		return MessageRouteTurn
	case mailboxSupported == nil:
		return MessageRouteUndecided
	case *mailboxSupported:
		return MessageRouteMailbox
	}
	return MessageRouteTurn
}

func PeerProtocolSupportsMailbox(negotiated, minimum uint32) bool {
	return negotiated >= RelayColocatedP2PProtocol && minimum <= negotiated
}

type Admission uint8

const (
	AdmissionAllowed Admission = iota
	AdmissionDestroyed
	AdmissionStopped
	AdmissionUnavailable
)

// Admit reports whether a session message may be sent to a session in state. A
// parked target takes it: the message starts its worker.
func Admit(state SessionState, ownChild, moving bool) Admission {
	switch {
	case state == SessionStateDestroyedWithDataLoss:
		return AdmissionDestroyed
	case ownChild:
		return AdmissionAllowed
	case state == SessionStateStopped && !moving:
		return AdmissionStopped
	case state == SessionStateDestroying || state == SessionStateStartupCleanup ||
		state == SessionStateLost || state == SessionStateError ||
		(state == SessionStateClosing && !moving):
		return AdmissionUnavailable
	}
	return AdmissionAllowed
}

type DeliveryRow struct {
	Key string
}

// DeliveryPhase is where a recipient's volatile delivery work stands.
type DeliveryPhase uint8

const (
	DeliveryPhaseReady DeliveryPhase = iota
	DeliveryPhasePreparing
	DeliveryPhaseOffered
	DeliveryPhasePersisting
)

// RecipientDelivery is the volatile per-recipient work. The store remains the
// owner of row disposition.
type RecipientDelivery struct {
	session   string
	pending   []DeliveryRow
	phase     DeliveryPhase
	blocked   *string
	attemptID *string
}

// AttemptResult is what came back from an offered attempt.
//
//sumtype:decl
type AttemptResult interface {
	isAttemptResult()
}

type AttemptResultAccepted struct{ Ordinal uint64 }

type AttemptResultFailed struct{ Reason string }

type AttemptResultDiscarded struct{}

type AttemptResultRetry struct{}

func (AttemptResultAccepted) isAttemptResult()  {}
func (AttemptResultFailed) isAttemptResult()    {}
func (AttemptResultDiscarded) isAttemptResult() {}
func (AttemptResultRetry) isAttemptResult()     {}

// DeliveryEvent is an input to DeliveryStep.
//
//sumtype:decl
type DeliveryEvent interface {
	isDeliveryEvent()
}

type DeliveryEventSweep struct{ AttemptID string }

type DeliveryEventAttemptRecorded struct{}

type DeliveryEventAttemptRecordFailed struct{}

type DeliveryEventAttemptSkipped struct{}

type DeliveryEventRefresh struct{ Rows []DeliveryRow }

type DeliveryEventPace struct{ Sweep bool }

type DeliveryEventRecipientObserved struct {
	Moving bool
	Parked bool
	Unpark bool
}

// DeliveryEventWorkerObserved: Protocol and ProtocolError are Rust's Options:
// nil for none.
type DeliveryEventWorkerObserved struct {
	Connected     bool
	Protocol      *uint32
	ProtocolError *string
	Quota         bool
}

type DeliveryEventRecipientReady struct {
	State        SessionState
	Disposition  RecipientDisposition
	RefuseClosed bool
	Failure      string
}

type DeliveryEventAttemptResult struct{ Result AttemptResult }

type DeliveryEventRowCommitted struct{}

type DeliveryEventRowCommitFailed struct{}

func (DeliveryEventSweep) isDeliveryEvent()               {}
func (DeliveryEventAttemptRecorded) isDeliveryEvent()     {}
func (DeliveryEventAttemptRecordFailed) isDeliveryEvent() {}
func (DeliveryEventAttemptSkipped) isDeliveryEvent()      {}
func (DeliveryEventRefresh) isDeliveryEvent()             {}
func (DeliveryEventPace) isDeliveryEvent()                {}
func (DeliveryEventRecipientObserved) isDeliveryEvent()   {}
func (DeliveryEventWorkerObserved) isDeliveryEvent()      {}
func (DeliveryEventRecipientReady) isDeliveryEvent()      {}
func (DeliveryEventAttemptResult) isDeliveryEvent()       {}
func (DeliveryEventRowCommitted) isDeliveryEvent()        {}
func (DeliveryEventRowCommitFailed) isDeliveryEvent()     {}

// DeliveryEffect is an output of DeliveryStep: what the caller must do next.
//
//sumtype:decl
type DeliveryEffect interface {
	isDeliveryEffect()
}

type DeliveryEffectSubmit struct {
	Key       string
	CommandID string
}

type DeliveryEffectPersistRow struct {
	Key   string
	Event RowEvent
}

type DeliveryEffectWait struct{ Key string }

type DeliveryEffectHoldMoving struct{}

type DeliveryEffectHoldParked struct{}

type DeliveryEffectUnpark struct{}

type DeliveryEffectProceed struct{}

type DeliveryEffectReady struct{}

type DeliveryEffectDeferred struct{}

type DeliveryEffectHold struct{ Reason string }

type DeliveryEffectRefuse struct{ Reason string }

func (DeliveryEffectSubmit) isDeliveryEffect()     {}
func (DeliveryEffectPersistRow) isDeliveryEffect() {}
func (DeliveryEffectWait) isDeliveryEffect()       {}
func (DeliveryEffectHoldMoving) isDeliveryEffect() {}
func (DeliveryEffectHoldParked) isDeliveryEffect() {}
func (DeliveryEffectUnpark) isDeliveryEffect()     {}
func (DeliveryEffectProceed) isDeliveryEffect()    {}
func (DeliveryEffectReady) isDeliveryEffect()      {}
func (DeliveryEffectDeferred) isDeliveryEffect()   {}
func (DeliveryEffectHold) isDeliveryEffect()       {}
func (DeliveryEffectRefuse) isDeliveryEffect()     {}

// DeliveryRecover is Rust's recover: the volatile delivery work of a
// recipient, from the rows the store still holds for it.
func DeliveryRecover(session string, rows []DeliveryRow) RecipientDelivery {
	return RecipientDelivery{
		session: session,
		pending: append([]DeliveryRow(nil), rows...),
		phase:   DeliveryPhaseReady,
	}
}

// Clone copies the work, so that editing one never shows in the other.
func (d RecipientDelivery) Clone() RecipientDelivery {
	d.pending = append([]DeliveryRow(nil), d.pending...)
	d.blocked = cloneStringPtr(d.blocked)
	d.attemptID = cloneStringPtr(d.attemptID)
	return d
}

// QuotaPromptID is the command ID of the quota-retry prompt a delivery key
// names, if it names one.
func QuotaPromptID(session, key string) (string, bool) {
	ordinal, ok := strings.CutPrefix(key, "quota-retry-"+session+"-")
	if !ok {
		return "", false
	}
	parsed, ok := deliveryParseU64(ordinal)
	if !ok {
		return "", false
	}
	return GeneratedPromptQuotaRetry.CommandID(parsed), true
}

// deliveryParseU64 is Rust's str::parse::<u64>: an optional leading plus, then
// decimal digits, with no overflow.
func deliveryParseU64(text string) (uint64, bool) {
	text = strings.TrimPrefix(text, "+")
	if text == "" {
		return 0, false
	}
	var value uint64
	for i := 0; i < len(text); i++ {
		digit := text[i]
		if digit < '0' || digit > '9' {
			return 0, false
		}
		next := value*10 + uint64(digit-'0')
		if value > (^uint64(0))/10 || next < value*10 {
			return 0, false
		}
		value = next
	}
	return value, true
}

func deliveryCommandID(session, key string) string {
	if id, ok := QuotaPromptID(session, key); ok {
		return id
	}
	return MailboxCommandID(key)
}

// deliverySessionStateDebug is Rust's {:?} of a SessionState: the variant
// name.
func deliverySessionStateDebug(state SessionState) string {
	var b strings.Builder
	for _, part := range strings.Split(string(state), "-") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// DeliveryStep applies one event to a recipient's delivery work and returns
// the effects the caller must carry out.
func DeliveryStep(state *RecipientDelivery, event DeliveryEvent) []DeliveryEffect {
	if refresh, ok := event.(DeliveryEventRefresh); ok {
		debugAssert(state.phase == DeliveryPhaseReady, "delivery rows refreshed while a delivery is in progress")
		state.pending = append([]DeliveryRow(nil), refresh.Rows...)
		return nil
	}
	if pace, ok := event.(DeliveryEventPace); ok {
		blockedPresent := false
		if state.blocked != nil {
			for _, row := range state.pending {
				if row.Key == *state.blocked {
					blockedPresent = true
					break
				}
			}
		}
		if RetryReady(blockedPresent, pace.Sweep) {
			return []DeliveryEffect{DeliveryEffectReady{}}
		}
		return []DeliveryEffect{DeliveryEffectDeferred{}}
	}
	if len(state.pending) == 0 {
		return nil
	}
	key := state.pending[0].Key
	popFront := func() { state.pending = state.pending[1:] }
	switch event := event.(type) {
	case DeliveryEventRecipientReady:
		if event.Disposition == RecipientDispositionClosedForGood && event.RefuseClosed {
			return []DeliveryEffect{DeliveryEffectRefuse{Reason: event.Failure}}
		}
		if event.Disposition == RecipientDispositionClosedForGood {
			return []DeliveryEffect{DeliveryEffectHold{Reason: fmt.Sprintf(
				"the session is permanently closed (state %s)", deliverySessionStateDebug(event.State))}}
		}
		if !event.State.HasLiveWorker() {
			return []DeliveryEffect{DeliveryEffectHold{Reason: fmt.Sprintf(
				"the session has no live worker (state %s)", deliverySessionStateDebug(event.State))}}
		}
		return []DeliveryEffect{DeliveryEffectProceed{}}
	case DeliveryEventWorkerObserved:
		switch {
		case event.ProtocolError != nil:
			return []DeliveryEffect{DeliveryEffectRefuse{Reason: *event.ProtocolError}}
		case !event.Connected:
			return []DeliveryEffect{DeliveryEffectHold{Reason: "the worker is not connected"}}
		case event.Quota:
			return []DeliveryEffect{DeliveryEffectProceed{}}
		case event.Protocol == nil:
			return []DeliveryEffect{DeliveryEffectHold{Reason: "the worker has not published its relay protocol"}}
		case *event.Protocol < RelayLegacyMailboxProtocol:
			return []DeliveryEffect{DeliveryEffectHold{Reason: fmt.Sprintf(
				"worker relay protocol %d cannot receive mailbox events", *event.Protocol)}}
		}
		return []DeliveryEffect{DeliveryEffectProceed{}}
	case DeliveryEventRecipientObserved:
		switch {
		case event.Moving:
			return []DeliveryEffect{DeliveryEffectHoldMoving{}}
		case event.Parked && !event.Unpark:
			return []DeliveryEffect{DeliveryEffectHoldParked{}}
		case event.Parked && event.Unpark:
			return []DeliveryEffect{DeliveryEffectUnpark{}}
		}
		return []DeliveryEffect{DeliveryEffectProceed{}}
	case DeliveryEventSweep:
		if state.phase == DeliveryPhaseReady {
			state.phase = DeliveryPhasePreparing
			attemptID := event.AttemptID
			state.attemptID = &attemptID
			return []DeliveryEffect{DeliveryEffectPersistRow{
				Key: key,
				Event: RowEventBeginAttempt{
					AttemptID: event.AttemptID,
					CommandID: deliveryCommandID(state.session, key),
				},
			}}
		}
	case DeliveryEventAttemptRecorded:
		if state.phase == DeliveryPhasePreparing {
			state.phase = DeliveryPhaseOffered
			return []DeliveryEffect{DeliveryEffectSubmit{CommandID: deliveryCommandID(state.session, key), Key: key}}
		}
	case DeliveryEventAttemptRecordFailed:
		if state.phase == DeliveryPhasePreparing {
			state.phase = DeliveryPhaseReady
			state.blocked = &key
			state.attemptID = nil
			return []DeliveryEffect{DeliveryEffectWait{Key: key}}
		}
	case DeliveryEventAttemptSkipped:
		if state.phase == DeliveryPhasePreparing {
			state.phase = DeliveryPhaseReady
			state.attemptID = nil
			popFront()
			return nil
		}
	case DeliveryEventAttemptResult:
		offered := state.phase == DeliveryPhaseOffered
		inAttempt := offered || state.phase == DeliveryPhasePreparing
		switch result := event.Result.(type) {
		case AttemptResultAccepted:
			if offered {
				state.phase = DeliveryPhasePersisting
				if state.attemptID == nil {
					panic("offered delivery has an attempt")
				}
				return []DeliveryEffect{DeliveryEffectPersistRow{
					Event: RowEventAccepted{
						CommandID: deliveryCommandID(state.session, key),
						Ordinal:   result.Ordinal,
						AttemptID: *state.attemptID,
					},
					Key: key,
				}}
			}
		case AttemptResultFailed:
			if inAttempt {
				var attemptID *string
				if offered {
					attemptID = cloneStringPtr(state.attemptID)
				}
				state.phase = DeliveryPhasePersisting
				return []DeliveryEffect{DeliveryEffectPersistRow{
					Key:   key,
					Event: RowEventFailed{Reason: result.Reason, AttemptID: attemptID},
				}}
			}
		case AttemptResultDiscarded:
			if inAttempt {
				state.phase = DeliveryPhaseReady
				state.blocked = nil
				state.attemptID = nil
				popFront()
				return nil
			}
		case AttemptResultRetry:
			if inAttempt {
				state.phase = DeliveryPhaseReady
				state.blocked = &key
				return []DeliveryEffect{DeliveryEffectWait{Key: key}}
			}
		}
	case DeliveryEventRowCommitted:
		if state.phase == DeliveryPhasePersisting {
			state.phase = DeliveryPhaseReady
			state.blocked = nil
			state.attemptID = nil
			popFront()
			return nil
		}
	case DeliveryEventRowCommitFailed:
		if state.phase == DeliveryPhasePersisting {
			state.phase = DeliveryPhaseReady
			state.blocked = &key
			state.attemptID = nil
			return []DeliveryEffect{DeliveryEffectWait{Key: key}}
		}
	default:
	}
	return nil
}

func RetryReady(blockedPresent, sweep bool) bool {
	return !blockedPresent || sweep
}

// ApplyRow decides against the row read under the store writer's transaction.
func ApplyRow(row *OutboxRow, event RowEvent) RowDecision {
	switch event := event.(type) {
	case RowEventPeerAccepted:
		if !row.Accepted && row.Failure == nil && row.AttemptID == nil &&
			row.AcceptedCommandID == nil && row.AcceptedOrdinal == nil {
			return RowDecisionAccepted{CommandID: event.CommandID, Ordinal: event.Ordinal}
		}
	case RowEventPrune:
		if !row.Accepted {
			if row.AttemptID != nil {
				return RowDecisionUncertain{Reason: event.Reason}
			}
			return RowDecisionPruned{}
		}
	case RowEventAccepted:
		if row.AttemptID != nil && *row.AttemptID == event.AttemptID &&
			row.AttemptCommandID != nil && *row.AttemptCommandID == event.CommandID &&
			row.AcceptedCommandID == nil && row.AcceptedOrdinal == nil &&
			(!row.Accepted || row.UncertainReason != nil || (row.Failure != nil && *row.Failure != ClearedReason)) {
			return RowDecisionAccepted{CommandID: event.CommandID, Ordinal: event.Ordinal}
		}
	case RowEventBeginAttempt:
		if !row.Accepted && row.Failure == nil {
			return RowDecisionBeginAttempt{AttemptID: event.AttemptID, CommandID: event.CommandID}
		}
	case RowEventFailed:
		if equalStringPtr(event.AttemptID, row.AttemptID) && !row.Accepted && row.Failure == nil {
			return RowDecisionFailed{Reason: event.Reason}
		}
		if event.AttemptID == nil && row.AttemptID != nil && !row.Accepted && row.Failure == nil {
			return RowDecisionUncertain{Reason: event.Reason}
		}
	case RowEventStartupCleanup:
		if (event.ParentMessage || row.AttemptID != nil) &&
			!row.Accepted &&
			row.Failure == nil &&
			row.AcceptedCommandID == nil &&
			row.AcceptedOrdinal == nil {
			if row.AttemptID != nil {
				return RowDecisionUncertain{Reason: event.Reason}
			}
			return RowDecisionFailed{Reason: event.Reason}
		}
	case RowEventClear:
		if ClearDiscards(event.CarrierPresent, event.ExplicitlyAcknowledged) &&
			(!row.Accepted || row.UncertainReason != nil) {
			return RowDecisionDiscarded{}
		}
	case RowEventRestore:
		if event.Discarded || row.Failure != nil {
			break
		}
		if event.Delivered != nil {
			if row.UncertainReason != nil || (row.AttemptID != nil && !row.Accepted) {
				commandID := event.Delivered.CommandID
				if row.AttemptCommandID != nil {
					commandID = *row.AttemptCommandID
				}
				return RowDecisionAccepted{CommandID: commandID, Ordinal: event.Delivered.Ordinal}
			}
			return RowDecisionUnchanged{}
		}
		if row.UncertainReason != nil ||
			(!event.Retained &&
				((row.AttemptID != nil && !row.Accepted) ||
					(row.Accepted && row.AcceptedOrdinal != nil && *row.AcceptedOrdinal > event.CutOrdinal))) {
			return RowDecisionReoffer{}
		}
	}
	return RowDecisionUnchanged{}
}

// equalStringPtr is Rust's Option<String> equality.
func equalStringPtr(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
