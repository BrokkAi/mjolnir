// Port of the tests in mj-core/src/mailbox/delivery_machine.rs.

package core

import (
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"testing"
)

// deliveryActor adapts the restore probes' deterministic transitions to modelcheck.
type deliveryActor[S modelcheck.State[S], A any] struct {
	actions func(S) []A
	next    func(S, A) (S, bool)
}

func (deliveryActor[S, A]) Name() string { return "delivery" }
func (a deliveryActor[S, A]) Moves(s S) iter.Seq2[string, S] {
	return func(yield func(string, S) bool) {
		for _, action := range a.actions(s) {
			if next, ok := a.next(s.Clone(), action); ok && !yield(fmt.Sprint(action), next) {
				return
			}
		}
	}
}

func deliveryHasMoves[S modelcheck.State[S], A any](s S, actions func(S) []A, next func(S, A) (S, bool)) bool {
	for _, action := range actions(s) {
		if _, ok := next(s.Clone(), action); ok {
			return true
		}
	}
	return false
}

func deliveryInvariant[S any](name string, ok func(S) bool) func(S) error {
	return func(s S) error {
		if !ok(s) {
			return fmt.Errorf("%s", name)
		}
		return nil
	}
}

func checkDelivery[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], goals ...string) {
	t.Helper()
	res := sys.Acyclic("acyclic").Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, goal := range goals {
		if _, ok := res.Witness(goal); !ok {
			t.Errorf("missing witness %s", goal)
		}
	}
}

func checkDeliveryMutant[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], property string) {
	t.Helper()
	res := sys.Explore(modelcheck.Options{StopOnProperty: property})
	v, ok := res.Violation(property)
	if !ok {
		t.Fatalf("mutant did not violate %s (truncated=%t)", property, res.Truncated)
	}
	t.Log(modelcheck.FormatViolation(v))
}

func checkDeliveryMutantAcyclic[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], property string) {
	t.Helper()
	res := sys.Acyclic("acyclic").Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("mutant exploration truncated")
	}
	if v, ok := res.Violation("acyclic"); ok {
		t.Error(modelcheck.FormatViolation(v))
	}
	if v, ok := res.Violation(property); ok {
		t.Log(modelcheck.FormatViolation(v))
	} else {
		t.Fatalf("mutant did not violate %s", property)
	}
}

func dlvRowIsUnchanged(decision RowDecision) bool {
	_, unchanged := decision.(RowDecisionUnchanged)
	return unchanged
}

// --- review_decision_model ---

type reviewDecisionState struct {
	workerAnswered              bool
	workerPreviouslyAccepted    bool
	workerRetryChecked          bool
	workerAcknowledgedDuplicate bool
	carrier                     bool
	acknowledged                bool
	refusalDone                 bool
	refusalIsFailed             bool
	refusalIsUncertain          bool
	clearDone                   bool
	outboxDiscarded             bool
	projectionDiscarded         bool
}

type reviewDecisionAction uint8

const (
	reviewDecisionRetryWorker reviewDecisionAction = iota
	reviewDecisionRefuse
	reviewDecisionClear
)

type reviewDecisionModel struct {
	refuseAsUncertain bool
	discardConsumed   bool
}

func reviewDecisionRow(uncertain bool) OutboxRow {
	row := OutboxRow{
		Accepted:         uncertain,
		AttemptID:        ptrTo("attempt"),
		AttemptCommandID: ptrTo("command"),
	}
	if uncertain {
		row.UncertainReason = ptrTo("unknown")
	}
	return row
}

func (s reviewDecisionState) Clone() reviewDecisionState { return s }
func (s reviewDecisionState) Key() string {
	return fmt.Sprintf("worker_answered=%t\nworker_previously_accepted=%t\nworker_retry_checked=%t\nworker_acknowledged_duplicate=%t\ncarrier=%t\nacknowledged=%t\nrefusal_done=%t\nrefusal_is_failed=%t\nrefusal_is_uncertain=%t\nclear_done=%t\noutbox_discarded=%t\nprojection_discarded=%t", s.workerAnswered, s.workerPreviouslyAccepted, s.workerRetryChecked, s.workerAcknowledgedDuplicate, s.carrier, s.acknowledged, s.refusalDone, s.refusalIsFailed, s.refusalIsUncertain, s.clearDone, s.outboxDiscarded, s.projectionDiscarded)
}

func (reviewDecisionModel) InitStates() []reviewDecisionState {
	var states []reviewDecisionState
	for _, workerAnswered := range []bool{false, true} {
		for _, workerPreviouslyAccepted := range []bool{false, true} {
			for _, carrier := range []bool{false, true} {
				for _, acknowledged := range []bool{false, true} {
					states = append(states, reviewDecisionState{
						workerAnswered:           workerAnswered,
						workerPreviouslyAccepted: workerPreviouslyAccepted,
						carrier:                  carrier,
						acknowledged:             acknowledged,
					})
				}
			}
		}
	}
	return states
}

func (reviewDecisionModel) Actions(s reviewDecisionState) []reviewDecisionAction {
	var actions []reviewDecisionAction
	if s.workerAnswered && !s.workerRetryChecked {
		actions = append(actions, reviewDecisionRetryWorker)
	}
	if !s.refusalDone && (!s.workerAnswered || (s.workerRetryChecked && !s.workerAcknowledgedDuplicate)) {
		actions = append(actions, reviewDecisionRefuse)
	}
	if !s.clearDone {
		actions = append(actions, reviewDecisionClear)
	}
	return actions
}

func (m reviewDecisionModel) NextState(state reviewDecisionState, action reviewDecisionAction) (reviewDecisionState, bool) {
	next := state
	switch action {
	case reviewDecisionRetryWorker:
		// Abstract worker admission: retained keys are acknowledged before validation.
		next.workerRetryChecked = true
		next.workerAcknowledgedDuplicate = state.workerPreviouslyAccepted
	case reviewDecisionRefuse:
		next.refusalDone = true
		var attemptID *string
		if state.workerAnswered {
			attemptID = ptrTo("attempt")
		}
		row := reviewDecisionRow(false)
		decision := ApplyRow(&row, RowEventFailed{Reason: "refused", AttemptID: attemptID})
		_, next.refusalIsFailed = decision.(RowDecisionFailed)
		_, next.refusalIsUncertain = decision.(RowDecisionUncertain)
		if m.refuseAsUncertain && state.workerAnswered {
			next.refusalIsFailed = false
			next.refusalIsUncertain = true
		}
	case reviewDecisionClear:
		next.clearDone = true
		next.projectionDiscarded = ClearDiscards(state.carrier, state.acknowledged)
		row := reviewDecisionRow(true)
		_, next.outboxDiscarded = ApplyRow(&row, RowEventClear{
			CarrierPresent:         state.carrier && !m.discardConsumed,
			ExplicitlyAcknowledged: state.acknowledged && !m.discardConsumed,
		}).(RowDecisionDiscarded)
	}
	return next, true
}

func reviewDecisionSystem(m reviewDecisionModel) *modelcheck.System[reviewDecisionState] {
	return modelcheck.New(m.InitStates()...).
		Actor(deliveryActor[reviewDecisionState, reviewDecisionAction]{m.Actions, m.NextState}).
		Invariant("answered_refusal_is_definite", func(s reviewDecisionState) error {
			if s.refusalDone && ((s.workerAnswered && (!s.refusalIsFailed || s.refusalIsUncertain)) || (!s.workerAnswered && (!s.refusalIsUncertain || s.refusalIsFailed))) {
				return fmt.Errorf("refusal outcome does not match answer")
			}
			return nil
		}).Invariant("accepted_key_is_deduplicated_before_refusal", func(s reviewDecisionState) error {
		if s.workerRetryChecked && s.workerPreviouslyAccepted && (!s.workerAcknowledgedDuplicate || s.refusalDone) {
			return fmt.Errorf("accepted key was not deduplicated")
		}
		return nil
	}).Invariant("consumed_mail_is_not_discarded", func(s reviewDecisionState) error {
		if s.clearDone && (s.outboxDiscarded != s.projectionDiscarded || ((s.carrier || s.acknowledged) && s.outboxDiscarded)) {
			return fmt.Errorf("consumed mail discarded")
		}
		return nil
	}).Acyclic("delivery")
}

func TestReviewProperties(t *testing.T) {
	t.Parallel()
	res := reviewDecisionSystem(reviewDecisionModel{}).Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("review exploration truncated")
	}
}

func assertReviewMutant(t *testing.T, m reviewDecisionModel, property string) {
	t.Helper()
	res := reviewDecisionSystem(m).Explore(modelcheck.Options{StopOnProperty: property})
	v, ok := res.Violation(property)
	if !ok {
		t.Fatalf("review mutant did not violate %s", property)
	}
	t.Log(modelcheck.FormatViolation(v))
}

func TestAnsweredRefusalUncertainMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertReviewMutant(t, reviewDecisionModel{refuseAsUncertain: true}, "answered_refusal_is_definite")
}

func TestDiscardedConsumedMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertReviewMutant(t, reviewDecisionModel{discardConsumed: true}, "consumed_mail_is_not_discarded")
}

// A first accepted event can be leased and acknowledged while a second
// acceptance and its outbox receipt race a live checkpoint. Replay each
// ordering from scratch so sibling histories never share a relay or archive.
type mailCutTrace []string

func (s mailCutTrace) Clone() mailCutTrace { return slices.Clone(s) }
func (s mailCutTrace) Key() string         { return strings.Join(s, "\n") }

func (s mailCutTrace) actions() []string {
	has := func(step string) bool { return slices.Contains(s, step) }
	var actions []string
	if has("accept") && !has("receipt") {
		actions = append(actions, "receipt")
	}
	if has("restore") {
		return actions
	}
	if !has("accept") {
		actions = append(actions, "accept")
		if !has("lease") && !has("cut") {
			actions = append(actions, "lease")
		}
	}
	if has("lease") && !has("ack") {
		actions = append(actions, "ack")
	}
	if !has("cut") {
		actions = append(actions, "cut")
	} else if has("accept") {
		actions = append(actions, "restore")
	}
	return actions
}

func (s mailCutTrace) check(mutant string) error {
	if !slices.Contains(s, "restore") {
		return nil
	}
	first := MailboxEvent{Key: "first", Source: "operator", Body: MailboxEventBodyPlainText{Text: "older"}}
	second := MailboxEvent{Key: "second", Source: "operator", Body: MailboxEventBodyPlainText{Text: "newer"}}
	live := NewRelaySnapshot("recipient")
	accept := func(event MailboxEvent, ordinal uint64) error {
		return live.ApplyCommandQueued(event.Key, RelayCommandDeliverMailboxEvent{Event: event}, 0, false, ordinal, 0, nil)
	}
	if err := accept(first, 1); err != nil {
		return err
	}
	row := OutboxRow{AttemptID: ptrTo("old"), AttemptCommandID: &second.Key}
	var accepted, acknowledged, cut uint64
	var archive CanonicalMailbox
	for i, step := range s {
		ordinal := uint64(i + 2)
		switch step {
		case "lease":
			if err := live.ApplyMailboxHookLeaseCreated(&MailboxHookLease{
				LeaseID: "lease", HookEvent: "PostToolUse", Events: []MailboxEvent{first},
			}); err != nil {
				return err
			}
		case "ack":
			acknowledged = ordinal
			if err := live.ApplyMailboxEventsDelivered([]string{first.Key}, MailboxDeliveryPathToolHook, nil,
				ptrTo("PostToolUse"), []MailboxEvent{first}, ptrTo("lease"), nil, ordinal, nil); err != nil {
				return err
			}
		case "accept":
			accepted = ordinal
			if err := accept(second, ordinal); err != nil {
				return err
			}
		case "receipt":
			event := RowEventAccepted{CommandID: second.Key, Ordinal: accepted, AttemptID: "old"}
			if decision, ok := ApplyRow(&row, event).(RowDecisionAccepted); ok {
				row = OutboxRow{Accepted: true, AcceptedCommandID: &decision.CommandID, AcceptedOrdinal: &decision.Ordinal}
			}
		case "cut":
			cut = ordinal
			source := live
			switch mutant {
			case "lose-lease":
				source.MailboxHookLease = nil
			case "lose-pending":
				source.PendingMailboxEvents = nil
			}
			archive = source.MailboxAtCut()
		case "restore":
			switch mutant {
			case "read-live":
				archive = live.MailboxAtCut()
			case "reverse":
				slices.Reverse(archive.PendingEvents)
			case "duplicate":
				archive.PendingEvents = append(archive.PendingEvents, archive.PendingEvents...)
			case "forget-delivery":
				archive.DeliveredEventKeys = nil
			}
			session := CanonicalSessionSnapshot{Mailbox: &archive}
			dst := NewRelaySnapshot("recipient")
			if err := dst.RestoreMailbox(session.RestoredMailbox(true, mutant == "defer")); err != nil {
				return err
			}
			// The oracle uses only event order, never the contents of the cut.
			var pending []MailboxEvent
			var delivered map[string]uint64
			if acknowledged != 0 && acknowledged < cut {
				delivered = map[string]uint64{first.Key: acknowledged}
			} else {
				pending = append(pending, first)
			}
			if accepted < cut {
				pending = append(pending, second)
			}
			if dst.MailboxHookLease != nil || !mailboxEventsEqual(dst.PendingMailboxEvents, pending) ||
				!maps.Equal(dst.DeliveredMailboxEventKeys, delivered) {
				return fmt.Errorf("restored pending %v delivered %v lease %v, want %v %v and no lease",
					dst.PendingMailboxEvents, dst.DeliveredMailboxEventKeys, dst.MailboxHookLease, pending, delivered)
			}
			// Only the first event can be delivered. The second can be
			// retained only by the pending list, just as in buildMirrorMailboxCut.
			retained := slices.ContainsFunc(archive.PendingEvents, func(e MailboxEvent) bool { return e.Key == second.Key })
			event := RowEventRestore{CutOrdinal: cut, Retained: retained || mutant == "assume-retained"}
			_, reoffer := ApplyRow(&row, event).(RowDecisionReoffer)
			if reoffer != (accepted > cut) {
				return fmt.Errorf("reoffer %t for acceptance %d at cut %d", reoffer, accepted, cut)
			}
			if reoffer && (mutant != "unfenced" || row.AttemptID == nil) {
				row = OutboxRow{}
			}
		}
	}
	if slices.Contains(s, "receipt") && row.Accepted != (accepted < cut) {
		return fmt.Errorf("receipt settled=%t for acceptance %d at cut %d", row.Accepted, accepted, cut)
	}
	return nil
}

func mailCutSystem(mutant string) *modelcheck.System[mailCutTrace] {
	return modelcheck.New(mailCutTrace{}).
		Actor(deliveryActor[mailCutTrace, string]{mailCutTrace.actions, func(s mailCutTrace, step string) (mailCutTrace, bool) {
			return append(s, step), true
		}}).
		Invariant("accepted_mail_crosses_cut_once", func(s mailCutTrace) error { return s.check(mutant) })
}

func TestAcceptedMailboxAtCheckpoint(t *testing.T) {
	t.Parallel()
	sys := mailCutSystem("")
	witness := func(steps ...string) func(mailCutTrace) bool {
		return func(s mailCutTrace) bool { return slices.Equal(s, steps) }
	}
	sys.Reachable("leased_fifo", witness("lease", "accept", "receipt", "cut", "restore"))
	sys.Reachable("ack_before", witness("lease", "ack", "cut", "accept", "restore"))
	sys.Reachable("ack_after", witness("lease", "cut", "ack", "accept", "restore"))
	sys.Reachable("late_retained", witness("accept", "cut", "restore", "receipt"))
	sys.Reachable("late_fenced", witness("cut", "accept", "restore", "receipt"))
	checkDelivery(t, sys, "leased_fifo", "ack_before", "ack_after", "late_retained", "late_fenced")
}

func TestMailboxCutMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"lose-lease", "lose-pending", "read-live", "reverse", "duplicate",
		"forget-delivery", "defer", "assume-retained", "unfenced"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			checkDeliveryMutant(t, mailCutSystem(mutant), "accepted_mail_crosses_cut_once")
		})
	}
}

// --- restore_order_probe ---

type restoreOrderState struct {
	restored       bool
	receiptWritten bool
	rowAccepted    bool
	attemptPresent bool
}

type restoreOrderAction uint8

const (
	restoreOrderRestore restoreOrderAction = iota
	restoreOrderReceipt
)

type restoreOrderProbe struct {
	bypassFence bool
}

func (s restoreOrderState) Clone() restoreOrderState { return s }
func (s restoreOrderState) Key() string {
	return fmt.Sprintf("restored=%t\nreceipt_written=%t\nrow_accepted=%t\nattempt_present=%t", s.restored, s.receiptWritten, s.rowAccepted, s.attemptPresent)
}

func (restoreOrderProbe) InitStates() []restoreOrderState {
	// Worker accepted the message after the cut, with receipt in flight.
	return []restoreOrderState{{attemptPresent: true}}
}

func (restoreOrderProbe) Actions(s restoreOrderState) []restoreOrderAction {
	var actions []restoreOrderAction
	if !s.restored {
		actions = append(actions, restoreOrderRestore)
	}
	if !s.receiptWritten {
		actions = append(actions, restoreOrderReceipt)
	}
	return actions
}

func (p restoreOrderProbe) NextState(s restoreOrderState, action restoreOrderAction) (restoreOrderState, bool) {
	next := s
	row := OutboxRow{Accepted: s.rowAccepted}
	if s.rowAccepted {
		row.AcceptedCommandID = ptrTo("command")
		row.AcceptedOrdinal = ptrTo(uint64(2))
	}
	if s.attemptPresent {
		row.AttemptID = ptrTo("old")
		row.AttemptCommandID = ptrTo("command")
	}
	switch action {
	case restoreOrderRestore:
		next.restored = true
		if _, reoffer := ApplyRow(&row, RowEventRestore{CutOrdinal: 1}).(RowDecisionReoffer); reoffer {
			next.rowAccepted = false
			next.attemptPresent = false
		}
	case restoreOrderReceipt:
		next.receiptWritten = true
		if p.bypassFence && !s.attemptPresent {
			row.AttemptID = ptrTo("old")
			row.AttemptCommandID = ptrTo("command")
		}
		if _, accepted := ApplyRow(&row, RowEventAccepted{CommandID: "command", Ordinal: 2, AttemptID: "old"}).(RowDecisionAccepted); accepted {
			next.rowAccepted = true
			next.attemptPresent = false
		}
	}
	return next, true
}

func restoreOrderSystem(p restoreOrderProbe) *modelcheck.System[restoreOrderState] {
	return modelcheck.New(p.InitStates()...).
		Actor(deliveryActor[restoreOrderState, restoreOrderAction]{p.Actions, p.NextState}).
		Invariant("restore_reoffers_mail_after_cut", func(s restoreOrderState) error {
			if s.restored && s.receiptWritten && s.rowAccepted {
				return fmt.Errorf("late receipt accepted after restore")
			}
			return nil
		})
}

func TestRestoreReofferFencesLateReceipt(t *testing.T) {
	t.Parallel()
	res := restoreOrderSystem(restoreOrderProbe{}).Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("restore exploration truncated")
	}
}

func TestUnfencedRestoreReceiptMutantIsCaught(t *testing.T) {
	t.Parallel()
	res := restoreOrderSystem(restoreOrderProbe{bypassFence: true}).Explore(modelcheck.Options{StopOnProperty: "restore_reoffers_mail_after_cut"})
	v, ok := res.Violation("restore_reoffers_mail_after_cut")
	if !ok {
		t.Fatal("unfenced restore receipt mutant was not caught")
	}
	t.Log(modelcheck.FormatViolation(v))
}

type settledRestoreState struct {
	restored     bool
	retained     bool
	offeredAgain bool
}

type settledRestoreProbe struct{}

func (s settledRestoreState) Clone() settledRestoreState { return s }
func (s settledRestoreState) Key() string {
	return fmt.Sprintf("restored=%t\nretained=%t\noffered_again=%t", s.restored, s.retained, s.offeredAgain)
}

func (settledRestoreProbe) InitStates() []settledRestoreState {
	return []settledRestoreState{{retained: false}, {retained: true}}
}

func (settledRestoreProbe) Actions(state settledRestoreState) []restoreOrderAction {
	if !state.restored {
		return []restoreOrderAction{restoreOrderRestore}
	}
	return nil
}

func (settledRestoreProbe) NextState(state settledRestoreState, action restoreOrderAction) (settledRestoreState, bool) {
	if action != restoreOrderRestore {
		return settledRestoreState{}, false
	}
	row := OutboxRow{
		Accepted:          true,
		AcceptedCommandID: ptrTo("command"),
		AcceptedOrdinal:   ptrTo(uint64(2)),
	}
	_, reoffer := ApplyRow(&row, RowEventRestore{CutOrdinal: 1, Retained: state.retained}).(RowDecisionReoffer)
	return settledRestoreState{restored: true, retained: state.retained, offeredAgain: reoffer}, true
}

func TestRestoreReoffersOnlyReceiptsAbsentFromCut(t *testing.T) {
	t.Parallel()
	p := settledRestoreProbe{}
	res := modelcheck.New(p.InitStates()...).
		Actor(deliveryActor[settledRestoreState, restoreOrderAction]{p.Actions, p.NextState}).
		Invariant("restore_reoffers_mail_after_cut", func(s settledRestoreState) error {
			if s.restored && s.offeredAgain == s.retained {
				return fmt.Errorf("restore reoffer does not match retention")
			}
			return nil
		}).Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("settled restore exploration truncated")
	}
}

// --- sender_failure_probe ---

type senderFailureState struct {
	cleanup    bool
	failed     bool
	senderRead bool
	toldFailed bool
	uncertain  bool
}

type senderFailureAction uint8

const (
	senderFailureCleanup senderFailureAction = iota
	senderFailureSenderRead
)

type senderFailureProbe struct {
	dropAttempt         bool
	peerAcceptedInitial bool
}

func (s senderFailureState) Clone() senderFailureState { return s }
func (s senderFailureState) Key() string {
	return fmt.Sprintf("cleanup=%t\nfailed=%t\nsender_read=%t\ntold_failed=%t\nuncertain=%t", s.cleanup, s.failed, s.senderRead, s.toldFailed, s.uncertain)
}

func (senderFailureProbe) InitStates() []senderFailureState {
	// The worker has accepted; the daemon has not committed its receipt.
	return []senderFailureState{{}}
}

func (senderFailureProbe) Actions(s senderFailureState) []senderFailureAction {
	var actions []senderFailureAction
	if !s.cleanup {
		actions = append(actions, senderFailureCleanup)
	}
	if !s.senderRead {
		actions = append(actions, senderFailureSenderRead)
	}
	return actions
}

func (p senderFailureProbe) NextState(s senderFailureState, action senderFailureAction) (senderFailureState, bool) {
	next := s
	switch action {
	case senderFailureCleanup:
		next.cleanup = true
		row := OutboxRow{}
		if !p.dropAttempt && !p.peerAcceptedInitial {
			row.AttemptID = ptrTo("attempt")
			row.AttemptCommandID = ptrTo("command")
		}
		decision := ApplyRow(&row, RowEventStartupCleanup{Reason: "startup failed", ParentMessage: true})
		_, next.failed = decision.(RowDecisionFailed)
		_, next.uncertain = decision.(RowDecisionUncertain)
	case senderFailureSenderRead:
		next.senderRead = true
		next.toldFailed = s.failed
	}
	return next, true
}

func senderFailureSystem(p senderFailureProbe) *modelcheck.System[senderFailureState] {
	return modelcheck.New(p.InitStates()...).
		Actor(deliveryActor[senderFailureState, senderFailureAction]{p.Actions, p.NextState}).
		Invariant("sender_never_told_failed_after_acceptance", func(s senderFailureState) error {
			if s.toldFailed {
				return fmt.Errorf("sender told failed after acceptance")
			}
			return nil
		}).Reachable("cleanup_reports_uncertain", func(s senderFailureState) bool { return s.uncertain })
}

func TestSenderIsNotToldFailedAfterAcceptance(t *testing.T) {
	t.Parallel()
	res := senderFailureSystem(senderFailureProbe{}).Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("sender failure exploration truncated")
	}
	if _, ok := res.Witness("cleanup_reports_uncertain"); !ok {
		t.Fatal("missing uncertain cleanup witness")
	}
}

func TestCleanupIgnoringAttemptMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertSenderFailureMutant(t, senderFailureProbe{dropAttempt: true})
}

// Mutant: catch-up omitted its peer attempt before cleanup.
func TestPeerCatchupWithoutAttemptMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertSenderFailureMutant(t, senderFailureProbe{peerAcceptedInitial: true})
}

func assertSenderFailureMutant(t *testing.T, p senderFailureProbe) {
	t.Helper()
	res := senderFailureSystem(p).Explore(modelcheck.Options{StopOnProperty: "sender_never_told_failed_after_acceptance"})
	v, ok := res.Violation("sender_never_told_failed_after_acceptance")
	if !ok {
		t.Fatal("sender failure mutant was not caught")
	}
	t.Log(modelcheck.FormatViolation(v))
}

// --- attempt_race_model ---

type raceModelPhase uint8

const (
	racePhaseIdle raceModelPhase = iota
	racePhasePrepared
	racePhaseSent
	racePhaseCrashed
	racePhaseUncertain
	racePhaseSettled
)

type raceState struct {
	machine             RecipientDelivery
	row                 OutboxRow
	phase               raceModelPhase
	firstStarted        bool
	oldReplyPending     bool
	oldReplyRejected    bool
	oldReplyObserved    bool
	crashAvailable      bool
	crashedBeforeSubmit bool
	uncertaintySeen     bool
	workerAccepted      bool
	retryDeduplicated   bool
}

func cloneDeliveryRow(row OutboxRow) OutboxRow {
	row.Failure = cloneStringPtr(row.Failure)
	row.AcceptedCommandID = cloneStringPtr(row.AcceptedCommandID)
	if row.AcceptedOrdinal != nil {
		n := *row.AcceptedOrdinal
		row.AcceptedOrdinal = &n
	}
	row.AttemptID = cloneStringPtr(row.AttemptID)
	row.AttemptCommandID = cloneStringPtr(row.AttemptCommandID)
	row.UncertainReason = cloneStringPtr(row.UncertainReason)
	return row
}

func (s raceState) Clone() raceState {
	s.machine = s.machine.Clone()
	s.row = cloneDeliveryRow(s.row)
	return s
}

type raceAction uint8

const (
	raceActionBegin raceAction = iota
	raceActionSubmit
	raceActionCrash
	raceActionRestart
	raceActionCleanup
	raceActionRestore
	raceActionOldReceipt
	raceActionReceipt
)

type raceModel struct{}

func dlvDerefString(value *string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + *value + ")"
}

func dlvRowKey(row OutboxRow) string {
	ordinal := "None"
	if row.AcceptedOrdinal != nil {
		ordinal = fmt.Sprint(*row.AcceptedOrdinal)
	}
	return fmt.Sprintf("%v|%s|%s|%s|%s|%s|%s", row.Accepted, dlvDerefString(row.Failure), dlvDerefString(row.AcceptedCommandID),
		ordinal, dlvDerefString(row.AttemptID), dlvDerefString(row.AttemptCommandID), dlvDerefString(row.UncertainReason))
}

func dlvMachineKey(machine RecipientDelivery) string {
	keys := make([]string, len(machine.pending))
	for i, row := range machine.pending {
		keys[i] = row.Key
	}
	return fmt.Sprintf("%s|%v|%d|%s|%s", machine.session, keys, machine.phase, dlvDerefString(machine.blocked), dlvDerefString(machine.attemptID))
}

// Key is the state's Debug text in Rust: every field.
func (s raceState) Key() string {
	return fmt.Sprintf("machine=%s\nrow=%s\nphase=%v\nfirstStarted=%v\noldReplyPending=%v\noldReplyRejected=%v\noldReplyObserved=%v\ncrashAvailable=%v\ncrashedBeforeSubmit=%v\nuncertaintySeen=%v\nworkerAccepted=%v\nretryDeduplicated=%v", dlvMachineKey(s.machine), dlvRowKey(s.row), s.phase, s.firstStarted, s.oldReplyPending, s.oldReplyRejected, s.oldReplyObserved, s.crashAvailable, s.crashedBeforeSubmit, s.uncertaintySeen, s.workerAccepted, s.retryDeduplicated)
}

func (raceModel) InitStates() []raceState {
	base := raceState{
		machine:        DeliveryRecover("child", []DeliveryRow{{Key: "message"}}),
		phase:          racePhaseIdle,
		crashAvailable: true,
	}
	// A response to an earlier accepted delivery is still in flight.
	retry := base.Clone()
	retry.firstStarted = true
	retry.oldReplyPending = true
	retry.workerAccepted = true
	retry.crashAvailable = false
	retry.row.AttemptID = ptrTo("old")
	retry.row.AttemptCommandID = ptrTo(deliveryCommandID("child", "message"))
	return []raceState{base, retry}
}

func (raceModel) Actions(s raceState) []raceAction {
	var out []raceAction
	switch s.phase {
	case racePhaseIdle:
		out = append(out, raceActionBegin)
	case racePhasePrepared:
		out = append(out, raceActionSubmit)
		if s.crashAvailable {
			out = append(out, raceActionCrash)
		}
	case racePhaseSent:
		out = append(out, raceActionReceipt)
	case racePhaseCrashed:
		out = append(out, raceActionCleanup, raceActionRestart)
	case racePhaseUncertain:
		out = append(out, raceActionRestore)
	case racePhaseSettled:
	}
	if s.oldReplyPending && s.firstStarted &&
		(s.phase == racePhasePrepared || s.phase == racePhaseSent || s.phase == racePhaseSettled) {
		out = append(out, raceActionOldReceipt)
	}
	return out
}

func (raceModel) NextState(s raceState, action raceAction) (raceState, bool) {
	n := s.Clone()
	switch action {
	case raceActionBegin:
		id := "old"
		if n.firstStarted {
			id = "new"
		}
		effects := DeliveryStep(&n.machine, DeliveryEventSweep{AttemptID: id})
		if len(effects) == 0 {
			return raceState{}, false
		}
		persist, ok := effects[len(effects)-1].(DeliveryEffectPersistRow)
		if !ok {
			return raceState{}, false
		}
		begin, ok := ApplyRow(&n.row, persist.Event).(RowDecisionBeginAttempt)
		if !ok {
			return raceState{}, false
		}
		n.row.AttemptID = ptrTo(begin.AttemptID)
		n.row.AttemptCommandID = ptrTo(begin.CommandID)
		n.firstStarted = true
		n.phase = racePhasePrepared
	case raceActionSubmit:
		effects := DeliveryStep(&n.machine, DeliveryEventAttemptRecorded{})
		if len(effects) != 1 {
			return raceState{}, false
		}
		if _, ok := effects[0].(DeliveryEffectSubmit); !ok {
			return raceState{}, false
		}
		n.phase = racePhaseSent
		n.crashAvailable = false
		n.retryDeduplicated = n.retryDeduplicated || n.workerAccepted
		n.workerAccepted = true
	case raceActionCrash:
		n.crashAvailable = false
		n.crashedBeforeSubmit = true
		n.machine = DeliveryRecover("child", []DeliveryRow{{Key: "message"}})
		n.phase = racePhaseCrashed
	case raceActionCleanup:
		uncertain, ok := ApplyRow(&n.row, RowEventStartupCleanup{Reason: "startup failed", ParentMessage: true}).(RowDecisionUncertain)
		if !ok {
			return raceState{}, false
		}
		n.row.Accepted = true
		n.row.UncertainReason = ptrTo(uncertain.Reason)
		n.uncertaintySeen = true
		n.phase = racePhaseUncertain
	case raceActionRestart:
		n.phase = racePhaseIdle
	case raceActionRestore:
		if _, ok := ApplyRow(&n.row, RowEventRestore{CutOrdinal: 0}).(RowDecisionReoffer); !ok {
			return raceState{}, false
		}
		n.row.Accepted = false
		n.row.AttemptID = nil
		n.row.AttemptCommandID = nil
		n.row.UncertainReason = nil
		n.phase = racePhaseIdle
	case raceActionOldReceipt:
		n.oldReplyPending = false
		n.oldReplyObserved = true
		event := RowEventAccepted{CommandID: deliveryCommandID("child", "message"), Ordinal: 1, AttemptID: "old"}
		n.oldReplyRejected = dlvRowIsUnchanged(ApplyRow(&n.row, event))
	case raceActionReceipt:
		effects := DeliveryStep(&n.machine, DeliveryEventAttemptResult{Result: AttemptResultAccepted{Ordinal: 1}})
		if len(effects) == 0 {
			return raceState{}, false
		}
		persist, ok := effects[len(effects)-1].(DeliveryEffectPersistRow)
		if !ok {
			return raceState{}, false
		}
		accepted, ok := ApplyRow(&n.row, persist.Event).(RowDecisionAccepted)
		if !ok {
			return raceState{}, false
		}
		n.row.Accepted = true
		n.row.AcceptedCommandID = ptrTo(accepted.CommandID)
		n.row.AcceptedOrdinal = ptrTo(accepted.Ordinal)
		n.row.AttemptID = nil
		n.row.AttemptCommandID = nil
		DeliveryStep(&n.machine, DeliveryEventRowCommitted{})
		n.phase = racePhaseSettled
	}
	return n, true
}

func (m raceModel) system() *modelcheck.System[raceState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[raceState, raceAction]{m.Actions, m.NextState})
	sys.Invariant("terminal_mail_settled", deliveryInvariant("terminal_mail_settled", func(s raceState) bool {
		return deliveryHasMoves(s, m.Actions, m.NextState) || s.phase == racePhaseSettled
	}))
	sys.Invariant("old_receipt_cannot_accept_new_attempt", deliveryInvariant("old_receipt_cannot_accept_new_attempt", func(s raceState) bool {
		return !s.oldReplyObserved || s.oldReplyRejected
	}))
	sys.Invariant("sender_never_sees_uncertain_while_delivering", deliveryInvariant("sender_never_sees_uncertain_while_delivering", func(s raceState) bool {
		delivering := s.phase == racePhaseIdle || s.phase == racePhasePrepared || s.phase == racePhaseSent || s.phase == racePhaseCrashed
		return !delivering || SettledUncertainty(s.row.Accepted, s.row.UncertainReason) == nil
	}))
	sys.Reachable("crash_before_submit_uncertain_then_settled", func(s raceState) bool {
		return s.crashedBeforeSubmit && s.uncertaintySeen && s.phase == racePhaseSettled
	})
	sys.Reachable("old_receipt_rejected_retry_settles", func(s raceState) bool {
		return s.oldReplyRejected && s.retryDeduplicated && s.phase == racePhaseSettled
	})
	sys.Reachable("crash_before_submit_retries_and_accepts", func(s raceState) bool {
		return s.crashedBeforeSubmit && !s.uncertaintySeen && s.phase == racePhaseSettled
	})
	return sys
}

func TestCrashBeforeSubmitAndOverlappingRetrySettle(t *testing.T) {
	t.Parallel()
	model := raceModel{}
	checkDelivery(t, model.system(), "crash_before_submit_uncertain_then_settled", "old_receipt_rejected_retry_settles", "crash_before_submit_retries_and_accepts")
}

// --- model ---

func TestClosedRecipientNeverProceedsEvenWithStaleRunningState(t *testing.T) {
	t.Parallel()
	for _, refuseClosed := range []bool{false, true} {
		machine := DeliveryRecover("child", []DeliveryRow{{Key: "message"}})
		effects := DeliveryStep(&machine, DeliveryEventRecipientReady{
			State:        SessionStateRunning,
			Disposition:  RecipientDispositionClosedForGood,
			RefuseClosed: refuseClosed,
			Failure:      "closed",
		})
		if len(effects) != 1 {
			t.Fatalf("effects = %#v", effects)
		}
		if refuseClosed {
			if !isDeliveryEffect[DeliveryEffectRefuse](effects[0]) {
				t.Fatalf("effects = %#v", effects)
			}
		} else if !isDeliveryEffect[DeliveryEffectHold](effects[0]) {
			t.Fatalf("effects = %#v", effects)
		}
	}
}

func TestErrorReadinessUsesDurableRecipientDisposition(t *testing.T) {
	t.Parallel()
	for _, archived := range []bool{false, true} {
		machine := DeliveryRecover("child", []DeliveryRow{{Key: "message"}})
		state := SessionStateError
		result := DeliveryStep(&machine, DeliveryEventRecipientReady{
			State:        SessionStateError,
			Disposition:  RecipientDispositionOf(&state, nil, nil, archived, true, false),
			RefuseClosed: true,
			Failure:      "startup failed",
		})
		if len(result) != 1 {
			t.Fatalf("result = %#v", result)
		}
		if archived {
			if !isDeliveryEffect[DeliveryEffectRefuse](result[0]) {
				t.Fatalf("result = %#v", result)
			}
		} else if !isDeliveryEffect[DeliveryEffectHold](result[0]) {
			t.Fatalf("result = %#v", result)
		}
	}
}

func TestCandidateFiltersNeverExcludeARowTransition(t *testing.T) {
	t.Parallel()
	cleared := ClearedReason
	for _, accepted := range []bool{false, true} {
		for _, failure := range []*string{nil, &cleared, ptrTo("failure")} {
			for _, command := range []*string{nil, ptrTo("command")} {
				for _, ordinal := range []*uint64{nil, ptrTo(uint64(0)), ptrTo(uint64(1)), ptrTo(uint64(2))} {
					for _, attempt := range []bool{false, true} {
						for _, uncertain := range []bool{false, true} {
							row := OutboxRow{
								Accepted:          accepted,
								Failure:           failure,
								AcceptedCommandID: command,
								AcceptedOrdinal:   ordinal,
							}
							if attempt {
								row.AttemptID = ptrTo("attempt")
								row.AttemptCommandID = ptrTo("command")
							}
							if uncertain {
								row.UncertainReason = ptrTo("uncertain")
							}
							if accepted && !uncertain {
								if decision := ApplyRow(&row, RowEventClear{}); !dlvRowIsUnchanged(decision) {
									t.Fatalf("%+v: %#v", row, decision)
								}
							}
							if accepted {
								if decision := ApplyRow(&row, RowEventPrune{Reason: "stopped"}); !dlvRowIsUnchanged(decision) {
									t.Fatalf("%+v: %#v", row, decision)
								}
							}
							for _, parent := range []bool{false, true} {
								if accepted || failure != nil || command != nil || ordinal != nil || (!parent && !attempt) {
									decision := ApplyRow(&row, RowEventStartupCleanup{Reason: "failure", ParentMessage: parent})
									if !dlvRowIsUnchanged(decision) {
										t.Fatalf("%+v, parent=%v: %#v", row, parent, decision)
									}
								}
							}
							for _, retained := range []bool{false, true} {
								for _, delivered := range []*RowDelivered{nil, {CommandID: "mirror", Ordinal: 3}} {
									for _, discarded := range []bool{false, true} {
										decision := ApplyRow(&row, RowEventRestore{CutOrdinal: 1, Retained: retained, Delivered: delivered, Discarded: discarded})
										candidate := failure == nil &&
											((!accepted && attempt) || (accepted && uncertain) ||
												(accepted && !uncertain && ordinal != nil && *ordinal > 1))
										// The SQL stores uncertainty on the attempt row, so uncertainty without an
										// attempt is not representable.
										if !candidate && (!uncertain || attempt) && !dlvRowIsUnchanged(decision) {
											t.Fatalf("%+v, retained=%v, delivered=%v, discarded=%v: %#v", row, retained, delivered, discarded, decision)
										}
										if failure == nil && uncertain && !discarded {
											switch decision.(type) {
											case RowDecisionAccepted, RowDecisionReoffer:
											default:
												t.Fatalf("%+v, retained=%v, delivered=%v: %#v", row, retained, delivered, decision)
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
}

type mailPhase uint8

const (
	mailPhaseIdle mailPhase = iota
	mailPhaseSent
	mailPhaseAnswered
	mailPhasePersisting
)

type mailLifeKind uint8

const (
	mailLifeRunning mailLifeKind = iota
	mailLifeParked
	mailLifeSuspended
	mailLifeDestroyed
)

// mailLife is Rust's Life: Parked carries Unpark.
type mailLife struct {
	kind   mailLifeKind
	unpark bool
}

type mailMovingEffect uint8

const (
	mailMovingEffectNone mailMovingEffect = iota
	mailMovingEffectHold
	mailMovingEffectOther
	mailMovingEffectEmpty
)

type mailState struct {
	machine                    RecipientDelivery
	row                        OutboxRow
	phase                      mailPhase
	workerAccepted             bool
	receipt                    bool
	receiptProcessed           bool
	cleared                    bool
	discarded                  bool
	moving                     bool
	moveAvailable              bool
	movingAttemptAvailable     bool
	movingOfferHeld            bool
	movingEffect               mailMovingEffect
	cleanupAvailable           bool
	clearAvailable             bool
	crashAvailable             bool
	lossAvailable              bool
	firstAttempt               *string
	idChanged                  bool
	sentWhileMoving            bool
	crashedMidAttempt          bool
	clearedPending             bool
	offeredAfterClear          bool
	identityAvailable          bool
	identityRebound            bool
	admissionChecked           bool
	movingRefused              bool
	newerExists                bool
	newerDiscarded             bool
	replayAvailable            bool
	newerSettled               bool
	paceChecked                bool
	paceBypassed               bool
	retryBlocked               bool
	workerChecked              bool
	unavailableSubmitted       bool
	life                       mailLife
	lifeAvailable              bool
	replyLost                  bool
	pendingReceipt             RowEvent
	writeFailureAvailable      bool
	writeFailed                bool
	writeFailureBad            bool
	reofferedAfterWriteFailure bool
}

func (s mailState) Clone() mailState {
	s.machine = s.machine.Clone()
	s.row = cloneDeliveryRow(s.row)
	s.firstAttempt = cloneStringPtr(s.firstAttempt)
	return s
}

// Key is Rust's Hash for the state: all ordinals are the single receipt
// ordinal. Only the first command ID and whether a subsequent ID differs
// matter to the checked property.
func (s mailState) Key() string {
	return fmt.Sprintf("machine=%s\nrow=%s\nphase=%v\nworkerAccepted=%v\nreceipt=%v\nreceiptProcessed=%v\ncleared=%v\ndiscarded=%v\nmoving=%v\nmoveAvailable=%v\nmovingAttemptAvailable=%v\nmovingOfferHeld=%v\nmovingEffect=%v\ncleanupAvailable=%v\nclearAvailable=%v\ncrashAvailable=%v\nlossAvailable=%v\nfirstAttempt=%s\nidChanged=%v\nsentWhileMoving=%v\ncrashedMidAttempt=%v\nclearedPending=%v\nofferedAfterClear=%v\nidentityAvailable=%v\nidentityRebound=%v\nadmissionChecked=%v\nmovingRefused=%v\nnewerExists=%v\nnewerDiscarded=%v\nreplayAvailable=%v\nnewerSettled=%v\npaceChecked=%v\npaceBypassed=%v\nretryBlocked=%v\nworkerChecked=%v\nunavailableSubmitted=%v\nlife=%d:%t\nlifeAvailable=%v\nreplyLost=%v\npendingReceipt=%t\nwriteFailureAvailable=%v\nwriteFailed=%v\nwriteFailureBad=%v\nreofferedAfterWriteFailure=%v", dlvMachineKey(s.machine), dlvRowKey(s.row), s.phase, s.workerAccepted, s.receipt, s.receiptProcessed, s.cleared, s.discarded, s.moving, s.moveAvailable, s.movingAttemptAvailable, s.movingOfferHeld, s.movingEffect, s.cleanupAvailable, s.clearAvailable, s.crashAvailable, s.lossAvailable, dlvDerefString(s.firstAttempt), s.idChanged, s.sentWhileMoving, s.crashedMidAttempt, s.clearedPending, s.offeredAfterClear, s.identityAvailable, s.identityRebound, s.admissionChecked, s.movingRefused, s.newerExists, s.newerDiscarded, s.replayAvailable, s.newerSettled, s.paceChecked, s.paceBypassed, s.retryBlocked, s.workerChecked, s.unavailableSubmitted, s.life.kind, s.life.unpark, s.lifeAvailable, s.replyLost, s.pendingReceipt != nil, s.writeFailureAvailable, s.writeFailed, s.writeFailureBad, s.reofferedAfterWriteFailure)
}

type mailActionKind uint8

const (
	mailActionOffer mailActionKind = iota
	mailActionAccept
	mailActionReceipt
	mailActionCommitReceipt
	mailActionFailReceiptWrite
	mailActionCleanup
	mailActionClear
	mailActionMove
	mailActionUnmove
	mailActionCrash
	mailActionLoseReply
	mailActionRetryTick
	mailActionRebind
	mailActionCheckMovingAdmission
	mailActionEnqueueNewer
	mailActionReplayClear
	mailActionAcceptNewer
	mailActionNotifyWhileBlocked
	mailActionCheckUnavailableWorker
	mailActionPark
	mailActionParkWithoutWake
	mailActionSuspend
	mailActionResume
	mailActionDestroy
	mailActionRetryableRefusal
)

type mailMutant uint8

const (
	mailMutantNone mailMutant = iota
	mailMutantCleanupBlocksReceipt
	mailMutantRefuseMoving
	mailMutantProceedWhileMoving
	mailMutantUnparkWhileMoving
	mailMutantEmptyWhileMoving
	mailMutantReceiptRevivesClear
	mailMutantReplayClearsNewer
	mailMutantClearLeavesPending
	mailMutantReceiptWriteStuck
	mailMutantLivelock
)

type mailModel struct{ mutant mailMutant }

func (m *mailModel) InitStates() []mailState {
	return []mailState{{
		machine:                DeliveryRecover("child", []DeliveryRow{{Key: "message"}}),
		phase:                  mailPhaseIdle,
		moveAvailable:          true,
		movingAttemptAvailable: true,
		cleanupAvailable:       true,
		clearAvailable:         true,
		crashAvailable:         true,
		lossAvailable:          true,
		identityAvailable:      true,
		replayAvailable:        true,
		life:                   mailLife{kind: mailLifeRunning},
		lifeAvailable:          true,
		writeFailureAvailable:  true,
	}}
}

func (m *mailModel) Actions(s mailState) []mailActionKind {
	var out []mailActionKind
	if s.identityAvailable {
		out = append(out, mailActionRebind)
		return out
	}
	if !s.workerChecked {
		out = append(out, mailActionCheckUnavailableWorker)
		return out
	}
	if s.moving && !s.admissionChecked {
		out = append(out, mailActionCheckMovingAdmission)
	}
	if s.cleared && !s.newerExists {
		out = append(out, mailActionEnqueueNewer)
	}
	if s.newerExists && s.replayAvailable {
		out = append(out, mailActionReplayClear)
	}
	if s.newerExists && !s.newerSettled {
		out = append(out, mailActionAcceptNewer)
	}
	if s.retryBlocked && !s.paceChecked {
		out = append(out, mailActionNotifyWhileBlocked)
	}
	if s.lifeAvailable && s.phase == mailPhaseIdle && s.life.kind == mailLifeRunning && !s.row.Accepted {
		out = append(out, mailActionPark, mailActionParkWithoutWake, mailActionSuspend, mailActionDestroy)
	}
	if (s.life.kind == mailLifeParked && s.life.unpark) || s.life.kind == mailLifeSuspended {
		out = append(out, mailActionResume)
	}
	if m.mutant == mailMutantLivelock && s.phase == mailPhaseIdle && !s.row.Accepted {
		out = append(out, mailActionRetryTick)
	}
	if s.phase == mailPhaseIdle && !s.row.Accepted && s.row.Failure == nil &&
		(!s.moving || s.movingAttemptAvailable) && s.life.kind == mailLifeRunning {
		out = append(out, mailActionOffer)
	}
	if s.phase == mailPhaseSent {
		out = append(out, mailActionAccept)
		if s.lossAvailable {
			out = append(out, mailActionRetryableRefusal)
		}
	}
	if s.phase == mailPhaseAnswered {
		out = append(out, mailActionReceipt)
	}
	if s.phase == mailPhasePersisting {
		out = append(out, mailActionCommitReceipt)
		if s.writeFailureAvailable {
			out = append(out, mailActionFailReceiptWrite)
		}
	}
	if s.cleanupAvailable {
		out = append(out, mailActionCleanup)
	}
	if s.clearAvailable {
		out = append(out, mailActionClear)
	}
	if s.moveAvailable && !s.moving {
		out = append(out, mailActionMove)
	}
	if s.moving {
		out = append(out, mailActionUnmove)
	}
	if s.crashAvailable {
		out = append(out, mailActionCrash)
	}
	if s.lossAvailable && s.phase == mailPhaseAnswered {
		out = append(out, mailActionLoseReply)
	}
	return out
}

func (m *mailModel) NextState(s mailState, action mailActionKind) (mailState, bool) {
	n := s.Clone()
	switch action {
	case mailActionOffer:
		n.retryBlocked = false
		pace := DeliveryStep(&n.machine, DeliveryEventPace{Sweep: true})
		if len(pace) != 1 {
			return mailState{}, false
		}
		if _, ready := pace[0].(DeliveryEffectReady); !ready {
			return mailState{}, false
		}
		token := fmt.Sprintf("attempt-%v-%v-%v", n.crashAvailable, n.lossAvailable, n.writeFailureAvailable)
		sweep := DeliveryStep(&n.machine, DeliveryEventSweep{AttemptID: token})
		if len(sweep) == 0 {
			return mailState{}, false
		}
		persist, ok := sweep[len(sweep)-1].(DeliveryEffectPersistRow)
		if !ok {
			return mailState{}, false
		}
		begin := persist.Event
		effect := DeliveryStep(&n.machine, DeliveryEventRecipientObserved{Moving: n.moving})
		if n.moving {
			n.movingAttemptAvailable = false
			switch m.mutant {
			case mailMutantProceedWhileMoving:
				effect = []DeliveryEffect{DeliveryEffectProceed{}}
			case mailMutantUnparkWhileMoving:
				effect = []DeliveryEffect{DeliveryEffectUnpark{}}
			case mailMutantEmptyWhileMoving:
				effect = nil
			default:
			}
			switch {
			case len(effect) == 1 && isDeliveryEffect[DeliveryEffectHoldMoving](effect[0]):
				n.movingEffect = mailMovingEffectHold
			case len(effect) == 0:
				n.movingEffect = mailMovingEffectEmpty
			default:
				n.movingEffect = mailMovingEffectOther
			}
		}
		proceed := len(effect) == 1 && isDeliveryEffect[DeliveryEffectProceed](effect[0])
		if !proceed {
			n.movingOfferHeld = n.movingOfferHeld ||
				(n.moving && len(effect) == 1 && isDeliveryEffect[DeliveryEffectHoldMoving](effect[0]))
			DeliveryStep(&n.machine, DeliveryEventAttemptResult{Result: AttemptResultRetry{}})
			n.retryBlocked = true
			return n, true
		}
		started, ok := ApplyRow(&n.row, begin).(RowDecisionBeginAttempt)
		if !ok {
			return mailState{}, false
		}
		n.row.AttemptID = ptrTo(started.AttemptID)
		n.row.AttemptCommandID = ptrTo(started.CommandID)
		recorded := DeliveryStep(&n.machine, DeliveryEventAttemptRecorded{})
		if len(recorded) == 0 {
			return mailState{}, false
		}
		submit, ok := recorded[len(recorded)-1].(DeliveryEffectSubmit)
		if !ok {
			return mailState{}, false
		}
		n.offeredAfterClear = n.offeredAfterClear || n.clearedPending
		n.reofferedAfterWriteFailure = n.reofferedAfterWriteFailure || n.writeFailed
		if n.firstAttempt != nil {
			n.idChanged = n.idChanged || *n.firstAttempt != submit.CommandID
		} else {
			n.firstAttempt = ptrTo(submit.CommandID)
		}
		n.sentWhileMoving = n.sentWhileMoving || n.moving
		n.phase = mailPhaseSent
	case mailActionAccept:
		n.workerAccepted = true
		n.phase = mailPhaseAnswered
	case mailActionReceipt:
		effects := DeliveryStep(&n.machine, DeliveryEventAttemptResult{Result: AttemptResultAccepted{Ordinal: 1}})
		if len(effects) == 0 {
			return mailState{}, false
		}
		persist, ok := effects[len(effects)-1].(DeliveryEffectPersistRow)
		if !ok {
			return mailState{}, false
		}
		n.pendingReceipt = persist.Event
		n.phase = mailPhasePersisting
	case mailActionCommitReceipt:
		n.receiptProcessed = true
		if n.pendingReceipt == nil {
			return mailState{}, false
		}
		event := n.pendingReceipt
		n.pendingReceipt = nil
		var decision RowDecision
		switch {
		case m.mutant == mailMutantCleanupBlocksReceipt && (n.row.Failure != nil || n.row.UncertainReason != nil):
			decision = RowDecisionUnchanged{}
		case m.mutant == mailMutantReceiptRevivesClear && n.row.Failure != nil && *n.row.Failure == ClearedReason:
			decision = RowDecisionAccepted{CommandID: "mutant", Ordinal: 1}
		default:
			decision = ApplyRow(&n.row, event)
		}
		if accepted, ok := decision.(RowDecisionAccepted); ok {
			n.row.Accepted = true
			n.row.Failure = nil
			n.row.AcceptedCommandID = ptrTo(accepted.CommandID)
			n.row.AcceptedOrdinal = ptrTo(accepted.Ordinal)
			n.row.AttemptID = nil
			n.row.AttemptCommandID = nil
			n.row.UncertainReason = nil
			n.receipt = true
		}
		DeliveryStep(&n.machine, DeliveryEventRowCommitted{})
		n.phase = mailPhaseIdle
	case mailActionFailReceiptWrite:
		n.writeFailureAvailable = false
		n.lossAvailable = false
		n.writeFailed = true
		n.pendingReceipt = nil
		var effects []DeliveryEffect
		if m.mutant != mailMutantReceiptWriteStuck {
			effects = DeliveryStep(&n.machine, DeliveryEventRowCommitFailed{})
		}
		waiting := len(effects) == 1 && isDeliveryEffect[DeliveryEffectWait](effects[0])
		n.writeFailureBad = n.machine.phase != DeliveryPhaseReady || !waiting
		n.phase = mailPhaseIdle
	case mailActionCleanup:
		n.cleanupAvailable = false
		switch decision := ApplyRow(&n.row, RowEventStartupCleanup{Reason: "cleanup", ParentMessage: true}).(type) {
		case RowDecisionFailed:
			n.row.Accepted = true
			n.row.Failure = ptrTo(decision.Reason)
		case RowDecisionUncertain:
			n.row.Accepted = true
			n.row.UncertainReason = ptrTo(decision.Reason)
		default:
		}
	case mailActionClear:
		n.clearAvailable = false
		n.cleared = true
		n.clearedPending = !n.row.Accepted || n.row.UncertainReason != nil
		if m.mutant != mailMutantClearLeavesPending {
			if _, discarded := ApplyRow(&n.row, RowEventClear{}).(RowDecisionDiscarded); discarded {
				n.row.Accepted = true
				n.row.Failure = ptrTo(ClearedReason)
				n.row.AttemptID = nil
				n.row.AttemptCommandID = nil
				n.row.UncertainReason = nil
				n.discarded = true
			}
		}
	case mailActionMove:
		n.moveAvailable = false
		n.moving = true
	case mailActionUnmove:
		n.moving = false
	case mailActionCrash:
		n.retryBlocked = false
		n.crashedMidAttempt = n.phase != mailPhaseIdle
		n.crashAvailable = false
		n.phase = mailPhaseIdle
		n.pendingReceipt = nil
		var rows []DeliveryRow
		if !n.row.Accepted {
			rows = []DeliveryRow{{Key: "message"}}
		}
		n.machine = DeliveryRecover("child", rows)
	case mailActionLoseReply:
		n.lossAvailable = false
		n.writeFailureAvailable = false
		n.replyLost = true
		n.phase = mailPhaseIdle
		DeliveryStep(&n.machine, DeliveryEventAttemptResult{Result: AttemptResultRetry{}})
		n.retryBlocked = true
	case mailActionRetryTick:
	case mailActionRebind:
		n.identityAvailable = false
		first := MailboxEvent{
			Key:         "message",
			Source:      "sender",
			Wake:        true,
			CreatedAtMs: 0,
			Body:        MailboxEventBodyPlainText{Text: "first"},
		}
		second := first
		second.Body = MailboxEventBodyPlainText{Text: "different"}
		n.identityRebound = SameIdentity("child", &first, true, "child", &second, true) ||
			SameIdentity("child", &first, true, "other", &first, true)
	case mailActionCheckMovingAdmission:
		n.admissionChecked = true
		moving := m.mutant != mailMutantRefuseMoving
		n.movingRefused = Admit(SessionStateClosing, false, moving) != AdmissionAllowed
	case mailActionNotifyWhileBlocked:
		n.paceChecked = true
		effects := DeliveryStep(&n.machine, DeliveryEventPace{Sweep: false})
		n.paceBypassed = !(len(effects) == 1 && isDeliveryEffect[DeliveryEffectDeferred](effects[0]))
	case mailActionCheckUnavailableWorker:
		n.workerChecked = true
		effects := DeliveryStep(&n.machine, DeliveryEventWorkerObserved{Connected: false})
		n.unavailableSubmitted = !(len(effects) == 1 && isDeliveryEffect[DeliveryEffectHold](effects[0]))
	case mailActionPark, mailActionParkWithoutWake:
		n.lifeAvailable = false
		unpark := action == mailActionPark
		effects := DeliveryStep(&n.machine, DeliveryEventRecipientObserved{Moving: false, Parked: true, Unpark: unpark})
		var correct bool
		if unpark {
			correct = len(effects) == 1 && isDeliveryEffect[DeliveryEffectUnpark](effects[0])
		} else {
			correct = len(effects) == 1 && isDeliveryEffect[DeliveryEffectHoldParked](effects[0])
		}
		n.unavailableSubmitted = n.unavailableSubmitted || !correct
		n.life = mailLife{kind: mailLifeParked, unpark: unpark}
	case mailActionSuspend:
		n.lifeAvailable = false
		effects := DeliveryStep(&n.machine, DeliveryEventRecipientReady{
			State:       SessionStateStopped,
			Disposition: RecipientDispositionResumable,
		})
		n.unavailableSubmitted = n.unavailableSubmitted || !(len(effects) == 1 && isDeliveryEffect[DeliveryEffectHold](effects[0]))
		n.life = mailLife{kind: mailLifeSuspended}
	case mailActionDestroy:
		n.lifeAvailable = false
		effects := DeliveryStep(&n.machine, DeliveryEventRecipientReady{
			State:       SessionStateDestroyedWithDataLoss,
			Disposition: RecipientDispositionClosedForGood,
		})
		n.unavailableSubmitted = n.unavailableSubmitted || !(len(effects) == 1 && isDeliveryEffect[DeliveryEffectHold](effects[0]))
		n.life = mailLife{kind: mailLifeDestroyed}
	case mailActionRetryableRefusal:
		n.lossAvailable = false
		n.writeFailureAvailable = false
		n.phase = mailPhaseIdle
		DeliveryStep(&n.machine, DeliveryEventAttemptResult{Result: AttemptResultRetry{}})
		n.retryBlocked = true
	case mailActionResume:
		n.life = mailLife{kind: mailLifeRunning}
	case mailActionEnqueueNewer:
		n.newerExists = true
	case mailActionReplayClear:
		n.replayAvailable = false
		if !n.newerSettled && (m.mutant == mailMutantReplayClearsNewer || AdvanceClearFrontier(ptrTo(uint64(1)), 1)) {
			row := OutboxRow{}
			_, n.newerDiscarded = ApplyRow(&row, RowEventClear{}).(RowDecisionDiscarded)
		}
	case mailActionAcceptNewer:
		machine := DeliveryRecover("child", []DeliveryRow{{Key: "newer"}})
		sweep := DeliveryStep(&machine, DeliveryEventSweep{AttemptID: "newer-attempt"})
		if len(sweep) == 0 {
			return mailState{}, false
		}
		persist, ok := sweep[len(sweep)-1].(DeliveryEffectPersistRow)
		if !ok {
			return mailState{}, false
		}
		row := OutboxRow{}
		started, ok := ApplyRow(&row, persist.Event).(RowDecisionBeginAttempt)
		if !ok {
			return mailState{}, false
		}
		row.AttemptID = ptrTo(started.AttemptID)
		row.AttemptCommandID = ptrTo(started.CommandID)
		recorded := DeliveryStep(&machine, DeliveryEventAttemptRecorded{})
		if len(recorded) == 0 {
			return mailState{}, false
		}
		if _, ok := recorded[len(recorded)-1].(DeliveryEffectSubmit); !ok {
			return mailState{}, false
		}
		result := DeliveryStep(&machine, DeliveryEventAttemptResult{Result: AttemptResultAccepted{Ordinal: 1}})
		if len(result) == 0 {
			return mailState{}, false
		}
		persistReceipt, ok := result[len(result)-1].(DeliveryEffectPersistRow)
		if !ok {
			return mailState{}, false
		}
		_, n.newerSettled = ApplyRow(&row, persistReceipt.Event).(RowDecisionAccepted)
	}
	return n, true
}

// isDeliveryEffect is Rust's matches! against one variant of DeliveryEffect.
func isDeliveryEffect[T DeliveryEffect](effect DeliveryEffect) bool {
	_, ok := effect.(T)
	return ok
}

func (m *mailModel) system() *modelcheck.System[mailState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[mailState, mailActionKind]{m.Actions, m.NextState})
	sys.Invariant("stable_command_id", deliveryInvariant("stable_command_id", func(s mailState) bool { return !s.idChanged }))
	sys.Invariant("key_binds_one_body", deliveryInvariant("key_binds_one_body", func(s mailState) bool { return !s.identityRebound }))
	sys.Invariant("receipt_wins_over_cleanup", deliveryInvariant("receipt_wins_over_cleanup", func(s mailState) bool {
		return !s.receiptProcessed || s.cleared ||
			(s.row.Accepted && s.row.Failure == nil && s.row.AcceptedOrdinal != nil && *s.row.AcceptedOrdinal == 1)
	}))
	sys.Invariant("moving_recipient_holds_mail", deliveryInvariant("moving_recipient_holds_mail", func(s mailState) bool {
		return !s.sentWhileMoving && !s.movingRefused
	}))
	sys.Invariant("moving_offer_returns_hold", deliveryInvariant("moving_offer_returns_hold", func(s mailState) bool {
		return s.movingEffect == mailMovingEffectNone || s.movingEffect == mailMovingEffectHold
	}))
	sys.Invariant("blocked_retry_waits_for_sweep", deliveryInvariant("blocked_retry_waits_for_sweep", func(s mailState) bool { return !s.paceBypassed }))
	sys.Invariant("failed_receipt_write_remains_retryable", deliveryInvariant("failed_receipt_write_remains_retryable", func(s mailState) bool { return !s.writeFailureBad }))
	sys.Invariant("disconnected_worker_holds_mail", deliveryInvariant("disconnected_worker_holds_mail", func(s mailState) bool { return !s.unavailableSubmitted }))
	sys.Invariant("clear_discards_only_older_mail", deliveryInvariant("clear_discards_only_older_mail", func(s mailState) bool {
		return (!s.clearedPending ||
			(s.row.Failure != nil && *s.row.Failure == ClearedReason && !s.offeredAfterClear)) &&
			!s.newerDiscarded
	}))
	sys.Invariant("terminal_mail_settled", deliveryInvariant("terminal_mail_settled", func(s mailState) bool {
		return deliveryHasMoves(s, m.Actions, m.NextState) ||
			((s.row.Accepted || s.moving || s.life.kind != mailLifeRunning) && (!s.newerExists || s.newerSettled))
	}))
	sys.Reachable("daemon_crash_mid_attempt", func(s mailState) bool { return s.crashedMidAttempt })
	sys.Reachable("acceptance_reply_lost", func(s mailState) bool { return s.replyLost })
	sys.Reachable("clear_with_pending", func(s mailState) bool { return s.clearedPending })
	sys.Reachable("moving_offer_held", func(s mailState) bool { return s.movingOfferHeld })
	sys.Reachable("receipt_write_failure_reoffered", func(s mailState) bool { return s.reofferedAfterWriteFailure })
	sys.Reachable("terminal_state_reached", func(s mailState) bool {
		return !deliveryHasMoves(s, m.Actions, m.NextState)
	})
	return sys
}

func TestMailboxProperties(t *testing.T) {
	t.Parallel()
	model := &mailModel{}
	checkDelivery(t, model.system(), "daemon_crash_mid_attempt", "acceptance_reply_lost", "clear_with_pending", "moving_offer_held", "receipt_write_failure_reoffered", "terminal_state_reached")
}

func assertMailMutant(t *testing.T, mutant mailMutant, property string) {
	t.Helper()
	checkDeliveryMutant(t, (&mailModel{mutant: mutant}).system(), property)
}

// Hard-won: b0a5dd7c0: final cleanup masked an accepted worker message.
func TestCleanupReceiptMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantCleanupBlocksReceipt, "receipt_wins_over_cleanup")
}

// Hard-won: #1341: send_message refused a moving session as Closing.
func TestMovingAdmissionMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantRefuseMoving, "moving_recipient_holds_mail")
}

func TestMovingDeliveryGuardMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantProceedWhileMoving, "moving_recipient_holds_mail")
}

func TestMovingGuardUnparkMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantUnparkWhileMoving, "moving_offer_returns_hold")
}

func TestMovingGuardEmptyMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantEmptyWhileMoving, "moving_offer_returns_hold")
}

// Hard-won: 2b74434f9: a late receipt revived mail discarded by clear.
func TestLateReceiptAfterClearMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantReceiptRevivesClear, "clear_discards_only_older_mail")
}

// Hard-won: 2b74434f9: a replayed clear discarded newer queued mail.
func TestClearReplayMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantReplayClearsNewer, "clear_discards_only_older_mail")
}

func TestClearLeavesPendingMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantClearLeavesPending, "clear_discards_only_older_mail")
}

func TestFailedReceiptWriteStuckMutantIsCaught(t *testing.T) {
	t.Parallel()
	assertMailMutant(t, mailMutantReceiptWriteStuck, "failed_receipt_write_remains_retryable")
}

func TestDeliveryMachineLivelockMutantIsCaught(t *testing.T) {
	t.Parallel()
	res := (&mailModel{mutant: mailMutantLivelock}).system().Acyclic("acyclic").Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("livelock exploration truncated")
	}
	cycle, found := res.Violation("acyclic")
	if !found {
		t.Fatal("retry loop must be detected")
	}
	t.Log(modelcheck.FormatViolation(cycle))
}

// --- route_model ---

type routeState struct {
	slot               RequestSlot
	peerStarted        bool
	peerCommitted      bool
	peerSent           bool
	peerReleased       bool
	claimBusyTried     bool
	claimReadyTried    bool
	claimMailbox       bool
	daemonSelected     bool
	protocolSupported  bool
	protocolChanged    bool
	daemonReplyLost    bool
	daemonRetried      bool
	originalRoute      *MessageRoute
	routeChanged       bool
	bindingChecked     bool
	rebound            bool
	withdrawn          bool
	reclaimChecked     bool
	reclaimedWithdrawn bool
}

func (s routeState) Key() string {
	route := "None"
	if s.originalRoute != nil {
		route = fmt.Sprint(*s.originalRoute)
	}
	return fmt.Sprintf("slot=%v\npeerStarted=%v\npeerCommitted=%v\npeerSent=%v\npeerReleased=%v\nclaimBusyTried=%v\nclaimReadyTried=%v\nclaimMailbox=%v\ndaemonSelected=%v\nprotocolSupported=%v\nprotocolChanged=%v\ndaemonReplyLost=%v\ndaemonRetried=%v\noriginalRoute=%s\nrouteChanged=%v\nbindingChecked=%v\nrebound=%v\nwithdrawn=%v\nreclaimChecked=%v\nreclaimedWithdrawn=%v", s.slot, s.peerStarted, s.peerCommitted, s.peerSent, s.peerReleased, s.claimBusyTried, s.claimReadyTried, s.claimMailbox, s.daemonSelected, s.protocolSupported, s.protocolChanged, s.daemonReplyLost, s.daemonRetried, route, s.routeChanged, s.bindingChecked, s.rebound, s.withdrawn, s.reclaimChecked, s.reclaimedWithdrawn)
}

type routeAction uint8

const (
	routeActionStartPeer routeAction = iota
	routeActionCommitPeer
	routeActionSendPeer
	routeActionReleasePeer
	routeActionClaimDaemon
	routeActionSelectDaemon
	routeActionChangeProtocol
	routeActionLoseDaemonReply
	routeActionRetryDaemon
	routeActionRepeatID
	routeActionWithdraw
	routeActionReclaim
)

type routeMutant uint8

const (
	routeMutantNone routeMutant = iota
	routeMutantClaimIgnoresInFlight
	routeMutantRebind
)

type routesModel struct{ mutant routeMutant }

func routeChoose(s *routeState, route MessageRoute) {
	if s.originalRoute != nil {
		s.routeChanged = s.routeChanged || *s.originalRoute != route
	} else {
		s.originalRoute = ptrTo(route)
	}
}

func (s routeState) Clone() routeState {
	if s.originalRoute != nil {
		route := *s.originalRoute
		s.originalRoute = &route
	}
	return s
}

func (routesModel) InitStates() []routeState {
	return []routeState{{slot: RequestSlot{Queued: true}}}
}

func (routesModel) Actions(s routeState) []routeAction {
	var actions []routeAction
	if s.slot.Queued && !s.peerStarted {
		actions = append(actions, routeActionStartPeer)
	}
	if s.slot.PeerInFlight && !s.peerCommitted {
		actions = append(actions, routeActionCommitPeer)
	}
	if s.slot.PeerInFlight && s.peerCommitted && !s.peerSent {
		actions = append(actions, routeActionSendPeer)
	}
	if s.slot.PeerInFlight && s.peerSent && !s.peerReleased {
		actions = append(actions, routeActionReleasePeer)
	}
	claimNotTried := !s.claimReadyTried
	if s.slot.PeerInFlight {
		claimNotTried = !s.claimBusyTried
	}
	if s.slot.Queued && !s.slot.DaemonClaimed && claimNotTried {
		actions = append(actions, routeActionClaimDaemon)
	}
	if s.slot.DaemonClaimed && !s.daemonSelected {
		actions = append(actions, routeActionSelectDaemon)
	}
	if !s.protocolChanged {
		actions = append(actions, routeActionChangeProtocol)
	}
	if s.daemonSelected && !s.daemonReplyLost {
		actions = append(actions, routeActionLoseDaemonReply)
	}
	if s.daemonReplyLost && !s.daemonRetried {
		actions = append(actions, routeActionRetryDaemon)
	}
	if s.slot.Queued && !s.bindingChecked {
		actions = append(actions, routeActionRepeatID)
	}
	if s.slot.Queued && !s.slot.PeerInFlight && !s.slot.DaemonClaimed && !s.slot.PeerMailboxRouted && !s.withdrawn {
		actions = append(actions, routeActionWithdraw)
	}
	if s.withdrawn && !s.reclaimChecked {
		actions = append(actions, routeActionReclaim)
	}
	return actions
}

func (m routesModel) NextState(state routeState, action routeAction) (routeState, bool) {
	s := state
	if state.originalRoute != nil {
		s.originalRoute = ptrTo(*state.originalRoute)
	}
	switch action {
	case routeActionStartPeer:
		s.peerStarted = true
		if ClaimPeer(s.slot) == PeerClaimAcquire {
			s.slot.PeerInFlight = true
		}
	case routeActionCommitPeer:
		s.peerCommitted = true
		s.slot.PeerMailboxRouted = true
		routeChoose(&s, MessageRouteMailbox)
	case routeActionSendPeer:
		s.peerSent = true // ACK may be lost after worker acceptance.
	case routeActionReleasePeer:
		s.peerReleased = true
		s.slot.PeerInFlight = false
	case routeActionClaimDaemon:
		if s.slot.PeerInFlight {
			s.claimBusyTried = true
		} else {
			s.claimReadyTried = true
		}
		observed := s.slot
		if m.mutant == routeMutantClaimIgnoresInFlight {
			observed.PeerInFlight = false
		}
		if claim := ClaimDaemon(observed); claim.Kind == DaemonClaimKindClaim {
			s.slot.DaemonClaimed = true
			s.claimMailbox = claim.Mailbox
		}
	case routeActionSelectDaemon:
		s.daemonSelected = true
		route := MessageRouteFor(false, s.claimMailbox, false, ptrTo(s.protocolSupported))
		routeChoose(&s, route)
	case routeActionChangeProtocol:
		s.protocolChanged = true
		s.protocolSupported = true
	case routeActionLoseDaemonReply:
		s.daemonReplyLost = true
	case routeActionRetryDaemon:
		s.daemonRetried = true
		if s.originalRoute == nil {
			return routeState{}, false
		}
		first := *s.originalRoute
		route := MessageRouteFor(first == MessageRouteMailbox, s.claimMailbox, first == MessageRouteTurn, ptrTo(s.protocolSupported))
		routeChoose(&s, route)
	case routeActionRepeatID:
		s.bindingChecked = true
		// The incoming payload differs; an existing request must be prepared from the original.
		binding := BindRequest(m.mutant != routeMutantRebind, false, false)
		s.rebound = binding == RequestBindingIncoming
	case routeActionWithdraw:
		s.withdrawn = true
		s.slot.Queued = false
	case routeActionReclaim:
		s.reclaimChecked = true
		s.reclaimedWithdrawn = ReclaimWithdrawnRequest(s.slot.Queued)
	}
	return s, true
}

func (m routesModel) system() *modelcheck.System[routeState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[routeState, routeAction]{m.Actions, m.NextState})
	sys.Invariant("one_route_per_request", deliveryInvariant("one_route_per_request", func(s routeState) bool { return !s.routeChanged }))
	sys.Invariant("peer_request_id_binds_once", deliveryInvariant("peer_request_id_binds_once", func(s routeState) bool { return !s.rebound && !s.reclaimedWithdrawn }))
	sys.Reachable("claim_meets_in_flight_peer", func(s routeState) bool { return s.claimBusyTried })
	sys.Reachable("peer_reply_lost_then_daemon_claims", func(s routeState) bool {
		return s.peerSent && s.peerReleased && s.claimMailbox
	})
	sys.Reachable("daemon_reply_lost_then_retried", func(s routeState) bool { return s.daemonRetried })
	sys.Reachable("withdrawn_reclaim_is_checked", func(s routeState) bool { return s.reclaimChecked })
	return sys
}

func TestRouteProperties(t *testing.T) {
	t.Parallel()
	model := routesModel{}
	checkDelivery(t, model.system(), "claim_meets_in_flight_peer", "peer_reply_lost_then_daemon_claims", "daemon_reply_lost_then_retried", "withdrawn_reclaim_is_checked")
}

func TestDaemonClaimIgnoresInFlightPeerMutantIsCaught(t *testing.T) {
	t.Parallel()
	checkDeliveryMutant(t, routesModel{mutant: routeMutantClaimIgnoresInFlight}.system(), "one_route_per_request")
}

func TestPeerRequestIDRebindsMutantIsCaught(t *testing.T) {
	t.Parallel()
	checkDeliveryMutant(t, routesModel{mutant: routeMutantRebind}.system(), "peer_request_id_binds_once")
}

// --- prune_model ---

type pruneState struct {
	checked   bool
	pruned    bool
	uncertain bool
}

type pruneAction uint8

const pruneActionCheck pruneAction = iota

type pruneProbe struct{ pruneBug bool }

func (s pruneState) Clone() pruneState { return s }
func (s pruneState) Key() string {
	return fmt.Sprintf("checked=%t\npruned=%t\nuncertain=%t\n", s.checked, s.pruned, s.uncertain)
}

func (pruneProbe) InitStates() []pruneState { return []pruneState{{}} }

func (pruneProbe) Actions(s pruneState) []pruneAction {
	if !s.checked {
		return []pruneAction{pruneActionCheck}
	}
	return nil
}

func (p pruneProbe) NextState(s pruneState, _ pruneAction) (pruneState, bool) {
	n := s
	n.checked = true
	row := OutboxRow{
		AttemptID:        ptrTo("attempt"),
		AttemptCommandID: ptrTo("command"),
	}
	var decision RowDecision
	if p.pruneBug {
		decision = RowDecisionPruned{}
	} else {
		decision = ApplyRow(&row, RowEventPrune{Reason: "stopped"})
	}
	_, n.pruned = decision.(RowDecisionPruned)
	_, n.uncertain = decision.(RowDecisionUncertain)
	return n, true
}

func (m pruneProbe) system() *modelcheck.System[pruneState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[pruneState, pruneAction]{m.Actions, m.NextState})
	sys.Invariant("prune_keeps_attempt", deliveryInvariant("prune_keeps_attempt", func(s pruneState) bool {
		return !s.checked || (!s.pruned && s.uncertain)
	}))
	return sys
}

func TestPruneProperties(t *testing.T) {
	t.Parallel()
	probe := pruneProbe{}
	checkDelivery(t, probe.system())
}

func TestPruneAttemptMutantIsCaught(t *testing.T) {
	t.Parallel()
	checkDeliveryMutant(t, pruneProbe{pruneBug: true}.system(), "prune_keeps_attempt")
}

// --- recipient_settlement_model ---

type settlementState struct {
	closed    bool
	inserted  bool
	attempt   bool
	uncertain bool
	failed    bool
	pruned    bool
	resumable bool
}

type settlementAction uint8

const (
	settlementActionInsert settlementAction = iota
	settlementActionTransition
)

type settlementMutant uint8

const (
	settlementMutantNone settlementMutant = iota
	settlementMutantDropAttempt
	settlementMutantSuspendIsClosed
	settlementMutantSkipInsert
	settlementMutantSkipTransition
	settlementMutantPruneAttempt
)

type settlementModel struct{ mutant settlementMutant }

func (s settlementState) Clone() settlementState { return s }
func (s settlementState) Key() string {
	return fmt.Sprintf("closed=%t\ninserted=%t\nattempt=%t\nuncertain=%t\nfailed=%t\npruned=%t\nresumable=%t\n", s.closed, s.inserted, s.attempt, s.uncertain, s.failed, s.pruned, s.resumable)
}

func (m settlementModel) settle(s *settlementState) {
	row := OutboxRow{Accepted: s.uncertain || s.failed}
	if s.failed {
		row.Failure = ptrTo("closed")
	}
	if s.attempt {
		row.AttemptID = ptrTo("peer")
		row.AttemptCommandID = ptrTo("command")
	}
	if s.uncertain {
		row.UncertainReason = ptrTo("closed")
	}
	disposition := RecipientDispositionResumable
	if s.closed && (!s.resumable || m.mutant == settlementMutantSuspendIsClosed) {
		disposition = RecipientDispositionClosedForGood
	}
	var decision RowDecision
	if m.mutant == settlementMutantPruneAttempt && s.attempt && s.closed && !s.resumable {
		decision = RowDecisionPruned{}
	} else {
		decision = SettleForRecipient(&row, disposition, UnattemptedDispositionPrune, "closed")
	}
	if _, ok := decision.(RowDecisionUncertain); ok {
		s.uncertain = true
	}
	if _, ok := decision.(RowDecisionFailed); ok {
		s.failed = true
	}
	if _, ok := decision.(RowDecisionPruned); ok {
		s.pruned = true
	}
}

func (settlementModel) InitStates() []settlementState {
	var states []settlementState
	for _, resumable := range []bool{false, true} {
		states = append(states, settlementState{resumable: resumable})
	}
	return states
}

func (settlementModel) Actions(s settlementState) []settlementAction {
	var actions []settlementAction
	if !s.inserted {
		actions = append(actions, settlementActionInsert)
	}
	if !s.closed {
		actions = append(actions, settlementActionTransition)
	}
	return actions
}

func (m settlementModel) NextState(state settlementState, action settlementAction) (settlementState, bool) {
	s := state
	switch action {
	case settlementActionInsert:
		s.inserted = true
		s.attempt = m.mutant != settlementMutantDropAttempt
		if m.mutant != settlementMutantSkipInsert {
			m.settle(&s)
		}
	case settlementActionTransition:
		s.closed = true
		if s.inserted && m.mutant != settlementMutantSkipTransition {
			m.settle(&s)
		}
	}
	return s, true
}

func (m settlementModel) system() *modelcheck.System[settlementState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[settlementState, settlementAction]{m.Actions, m.NextState})
	sys.Invariant("same_durable_outcome", deliveryInvariant("same_durable_outcome", func(s settlementState) bool {
		return !s.closed || !s.inserted ||
			(s.attempt && !s.failed && !s.pruned && s.uncertain != s.resumable)
	}))
	return sys
}

func TestRecipientSettlementOrders(t *testing.T) {
	t.Parallel()
	model := settlementModel{mutant: settlementMutantNone}
	checkDelivery(t, model.system())
}

func TestRecipientSettlementMutants(t *testing.T) {
	t.Parallel()
	for _, mutant := range []settlementMutant{
		settlementMutantDropAttempt,
		settlementMutantSuspendIsClosed,
		settlementMutantSkipInsert,
		settlementMutantSkipTransition,
		settlementMutantPruneAttempt,
	} {
		model := settlementModel{mutant: mutant}
		checkDeliveryMutantAcyclic(t, model.system(), "same_durable_outcome")
	}
}

// --- peer_refusal_model ---

type peerRefusalState struct {
	checked   bool
	bypassed  bool
	attempted bool
}

type peerRefusalAction uint8

const peerRefusalActionCheck peerRefusalAction = iota

type peerRefusalModel struct {
	bypassBug  bool
	attemptBug bool
}

func (s peerRefusalState) Clone() peerRefusalState { return s }
func (s peerRefusalState) Key() string {
	return fmt.Sprintf("checked=%t\nbypassed=%t\nattempted=%t\n", s.checked, s.bypassed, s.attempted)
}

func (peerRefusalModel) InitStates() []peerRefusalState { return []peerRefusalState{{}} }

func (peerRefusalModel) Actions(s peerRefusalState) []peerRefusalAction {
	if !s.checked {
		return []peerRefusalAction{peerRefusalActionCheck}
	}
	return nil
}

func (m peerRefusalModel) NextState(_ peerRefusalState, _ peerRefusalAction) (peerRefusalState, bool) {
	evidence := PeerEvidenceFor(true, &PeerClaimEvidence{Mailbox: true, Evidence: ptrTo(false)})
	bypassed := PeerBypassesAdmission(evidence)
	if m.bypassBug {
		bypassed = evidence.Mailbox
	}
	attempted := PeerBypassesAdmission(evidence)
	if m.attemptBug {
		attempted = evidence.Mailbox
	}
	return peerRefusalState{checked: true, bypassed: bypassed, attempted: attempted}, true
}

func (m peerRefusalModel) system() *modelcheck.System[peerRefusalState] {
	sys := modelcheck.New(m.InitStates()...).Actor(deliveryActor[peerRefusalState, peerRefusalAction]{m.Actions, m.NextState})
	sys.Invariant("refusal_runs_admission", deliveryInvariant("refusal_runs_admission", func(s peerRefusalState) bool { return !s.bypassed }))
	sys.Invariant("refusal_creates_no_attempt", deliveryInvariant("refusal_creates_no_attempt", func(s peerRefusalState) bool { return !s.attempted }))
	return sys
}

func TestRefusalAndMutants(t *testing.T) {
	t.Parallel()
	model := peerRefusalModel{}
	checkDelivery(t, model.system())
	for _, row := range []struct {
		bypassBug, attemptBug bool
		property              string
	}{
		{true, false, "refusal_runs_admission"},
		{false, true, "refusal_creates_no_attempt"},
	} {
		model := peerRefusalModel{bypassBug: row.bypassBug, attemptBug: row.attemptBug}
		checkDeliveryMutantAcyclic(t, model.system(), row.property)
	}
}
