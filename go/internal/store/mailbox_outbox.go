// Port of mj-store/src/mailbox_outbox.rs.

// The mailbox outbox's wake signal, delivery outcomes and command ids. The
// daemon's delivery owner is daemon::mailbox_delivery.

package store

import (
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const trustedParentMessageProtocolError = "This queued parent message reached an older mj worker that cannot receive structured mailbox events; it was not delivered."
const sessionMessageProtocolError = "This queued session message reached an older mj worker that cannot receive its sender information; it was not delivered."

// outboxNotifyChannel is tokio's Notify for the outbox: one stored permit,
// taken by the next waiter.
var outboxNotifyChannel = make(chan struct{}, 1)

// OutboxNotify is the channel the delivery owner waits on; a receive takes
// the permit NotifyMailboxOutboxChanged stored.
func OutboxNotify() <-chan struct{} {
	return outboxNotifyChannel
}

func signalOutboxNotify() {
	select {
	case outboxNotifyChannel <- struct{}{}:
	default:
	}
}

// NotifyMailboxOutboxChanged wakes the delivery owner for a full scan after a
// producer commits changes without naming individual target sessions.
func NotifyMailboxOutboxChanged() {
	changedMailboxTargets.Lock()
	changedMailboxTargets.deliveryAll = true
	changedMailboxTargets.deliveryIDs = nil
	changedMailboxTargets.Unlock()
	signalOutboxNotify()
}

// changedMailboxTargets coalesces target-scoped delivery and report wakes.
var changedMailboxTargets struct {
	sync.Mutex
	ids         map[string]struct{}
	deliveryIDs map[string]struct{}
	deliveryAll bool
	questions   bool
	reloaded    bool
}

func recordDeliveryTargetLocked(id string) {
	if changedMailboxTargets.deliveryAll {
		return
	}
	if changedMailboxTargets.deliveryIDs == nil {
		changedMailboxTargets.deliveryIDs = make(map[string]struct{})
	}
	changedMailboxTargets.deliveryIDs[id] = struct{}{}
}

// txMailboxTargets binds touched mailbox_outbox targets to an in-flight
// transaction so callers emit NotifyMailboxTargetChanged for the actual rows
// inserted (for example a parent receiving a forwarded child question) only
// after Commit succeeds, and discard them on rollback or panic.
var txMailboxTargets struct {
	sync.Mutex
	byTx map[*Transaction]map[string]struct{}
}

func trackTxMailboxTargets(tx *Transaction) func(committed *bool) {
	txMailboxTargets.Lock()
	if txMailboxTargets.byTx == nil {
		txMailboxTargets.byTx = make(map[*Transaction]map[string]struct{})
	}
	txMailboxTargets.byTx[tx] = make(map[string]struct{})
	txMailboxTargets.Unlock()
	return func(committed *bool) {
		txMailboxTargets.Lock()
		targets := txMailboxTargets.byTx[tx]
		delete(txMailboxTargets.byTx, tx)
		txMailboxTargets.Unlock()
		if committed == nil || !*committed {
			return
		}
		for id := range targets {
			NotifyMailboxTargetChanged(id)
		}
	}
}

func recordTxMailboxTarget(conn Queryer, targetSessionID string) {
	tx, ok := conn.(*Transaction)
	if !ok || targetSessionID == "" {
		return
	}
	txMailboxTargets.Lock()
	if targets, tracked := txMailboxTargets.byTx[tx]; tracked {
		targets[targetSessionID] = struct{}{}
	}
	txMailboxTargets.Unlock()
}

// NotifyReportTargetChanged wakes report reconciliation for a session whose
// durable report inputs changed without scheduling an outbox delivery read.
func NotifyReportTargetChanged(id string) {
	changedMailboxTargets.Lock()
	if changedMailboxTargets.ids == nil {
		changedMailboxTargets.ids = make(map[string]struct{})
	}
	changedMailboxTargets.ids[id] = struct{}{}
	changedMailboxTargets.Unlock()
	signalOutboxNotify()
}

// NotifyMailboxTargetChanged is called after committing a target's mailbox change.
func NotifyMailboxTargetChanged(id string) {
	changedMailboxTargets.Lock()
	if changedMailboxTargets.ids == nil {
		changedMailboxTargets.ids = make(map[string]struct{})
	}
	changedMailboxTargets.ids[id] = struct{}{}
	recordDeliveryTargetLocked(id)
	changedMailboxTargets.Unlock()
	signalOutboxNotify()
}

// NotifyMailboxDeliveryTargetChanged wakes outbox delivery for one session
// whose runtime delivery readiness changed without altering report state.
func NotifyMailboxDeliveryTargetChanged(id string) {
	changedMailboxTargets.Lock()
	recordDeliveryTargetLocked(id)
	changedMailboxTargets.Unlock()
	signalOutboxNotify()
}

// DrainMailboxDeliveryWake reports either a full scan request (full == true) or
// the distinct target sessions queued since the previous drain.
func DrainMailboxDeliveryWake() ([]string, bool) {
	changedMailboxTargets.Lock()
	full := changedMailboxTargets.deliveryAll
	changedMailboxTargets.deliveryAll = false
	var ids []string
	if !full && len(changedMailboxTargets.deliveryIDs) > 0 {
		ids = make([]string, 0, len(changedMailboxTargets.deliveryIDs))
		for id := range changedMailboxTargets.deliveryIDs {
			ids = append(ids, id)
		}
	}
	changedMailboxTargets.deliveryIDs = nil
	changedMailboxTargets.Unlock()
	return ids, full
}

func DrainChangedMailboxTargets() []string {
	changedMailboxTargets.Lock()
	ids := make([]string, 0, len(changedMailboxTargets.ids))
	for id := range changedMailboxTargets.ids {
		ids = append(ids, id)
	}
	changedMailboxTargets.ids = nil
	changedMailboxTargets.Unlock()
	return ids
}

// NotifyMailboxReloaded makes the mailbox look through everything again, as
// at startup: a change may be stored that was never announced.
func NotifyMailboxReloaded() {
	changedMailboxTargets.Lock()
	changedMailboxTargets.reloaded = true
	changedMailboxTargets.Unlock()
	NotifyMailboxOutboxChanged()
}

// DrainMailboxReloaded is whether NotifyMailboxReloaded was called since the
// previous call.
func DrainMailboxReloaded() bool {
	changedMailboxTargets.Lock()
	defer changedMailboxTargets.Unlock()
	reloaded := changedMailboxTargets.reloaded
	changedMailboxTargets.reloaded = false
	return reloaded
}

func NotifySubagentQuestionsChanged() {
	changedMailboxTargets.Lock()
	changedMailboxTargets.questions = true
	changedMailboxTargets.Unlock()
	signalOutboxNotify()
}

func DrainSubagentQuestionsChanged() bool {
	changedMailboxTargets.Lock()
	changed := changedMailboxTargets.questions
	changedMailboxTargets.questions = false
	changedMailboxTargets.Unlock()
	return changed
}

// MailboxEventDelivery is how a mailbox event's delivery ended, or what it
// still waits for.
//
//sumtype:decl
type MailboxEventDelivery interface {
	isMailboxEventDelivery()
}

// MailboxEventDeliveryPending is not delivered yet; the text says what
// delivery waits for.
type MailboxEventDeliveryPending struct{ Value string }

type MailboxEventDeliveryAccepted struct{ Value uint64 }

type MailboxEventDeliveryDiscarded struct{}

type MailboxEventDeliveryFailed struct{ Value string }

func (MailboxEventDeliveryPending) isMailboxEventDelivery()   {}
func (MailboxEventDeliveryAccepted) isMailboxEventDelivery()  {}
func (MailboxEventDeliveryDiscarded) isMailboxEventDelivery() {}
func (MailboxEventDeliveryFailed) isMailboxEventDelivery()    {}

// PublishedWorkerRelayProtocol reads the worker protocol only from the
// protocol version published in the session manager's current snapshot.
// Request admission and outbox delivery use this same fact.
func PublishedWorkerRelayProtocol(snapshot *core.ManagedSessionSnapshot) *uint32 {
	if snapshot == nil {
		return nil
	}
	return snapshot.Operational.Get().RelayProtocolVersion
}

// TrustedParentMessageProtocolError is the refusal for a structured parent
// message to a worker older than the structured mailbox protocol; empty when
// the worker can take it or its protocol is unknown.
func TrustedParentMessageProtocolError(protocol *uint32) (string, bool) {
	if protocol != nil && *protocol < core.RelayStructuredMailboxProtocol {
		return trustedParentMessageProtocolError, true
	}
	return "", false
}

// SessionMessageProtocolError is the refusal for a session message to a
// worker older than the session message protocol.
func SessionMessageProtocolError(protocol *uint32) (string, bool) {
	if protocol != nil && *protocol < core.RelaySessionMessageProtocol {
		return sessionMessageProtocolError, true
	}
	return "", false
}

// MailboxCommandID is core.MailboxCommandID, re-exported as Rust's store
// does.
func MailboxCommandID(eventKey string) string {
	return core.MailboxCommandID(eventKey)
}
