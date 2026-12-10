// Port of mj-worker/src/relay/view.rs.
//
// The relay's lock-free views: read-only facts the relay publishes when its
// lock is released, so a request that needs only those facts is answered
// without taking the lock.

package worker

import "github.com/BrokkAi/mjolnir/go/internal/core"

// drainGateSnapshot is what the mailbox drain gate needs to know to tell an
// empty Claude or Codex hook from one that must take the relay lock. A
// snapshot is immutable once published, and equal facts are equal snapshots.
// An absent Option is a false presence flag beside a zero value, so a
// snapshot compares with ==.
type drainGateSnapshot struct {
	harnessTurns           HarnessTurnPolicy
	nativeSessionID        string
	hasNativeSessionID     bool
	mailboxDeliveryMode    core.MailboxDeliveryMode
	hasMailboxDeliveryMode bool
	checkpointCutOrClosing bool
	quiesced               bool
	hasActiveLease         bool
	acpStealsWakePending   bool
	reserveCodexSteerable  bool
	reserveCodexParent     bool
	hasPendingAny          bool
	hasPendingNonSteerable bool
	hasPendingNonParent    bool
	hasPostToolBatchSteer  bool
}

// drainGateSnapshot is the drain gate's view of the relay as it stands.
func (r *DurableRelay) drainGateSnapshot() drainGateSnapshot {
	if drainGateAudit && r.ClosePending() && !r.SealedByClose() {
		panic("an accepted Close must have sealed the relay")
	}
	hasPendingAny, hasPendingNonSteerable, hasPendingNonParent, hasWakingUnleased, hasSteerableUnleased := false, false, false, false, false
	for _, event := range r.unleasedPendingMailboxEvents() {
		hasPendingAny = true
		if event.IsCodexSteerable() {
			hasSteerableUnleased = true
		} else {
			hasPendingNonSteerable = true
		}
		if !event.IsParentMessage() {
			hasPendingNonParent = true
		}
		if event.Wake {
			hasWakingUnleased = true
		}
		if hasPendingNonSteerable && hasPendingNonParent && hasWakingUnleased && hasSteerableUnleased {
			break
		}
	}
	gate := drainGateSnapshot{
		harnessTurns:           r.harnessTurns,
		checkpointCutOrClosing: r.hasLiveCheckpointCut() || r.SealedByClose(),
		quiesced:               r.isQuiesced(),
		hasActiveLease:         r.activeHookLease != nil || r.snapshot.MailboxHookLease != nil,
		acpStealsWakePending:   hasWakingUnleased && r.acpCanSteerMailboxWake(),
		reserveCodexSteerable:  hasSteerableUnleased && r.codexCanSteerMailboxWake(),
		reserveCodexParent:     r.codexSteerableSteering(),
		hasPendingAny:          hasPendingAny,
		hasPendingNonSteerable: hasPendingNonSteerable,
		hasPendingNonParent:    hasPendingNonParent,
	}
	if r.snapshot.NativeSessionID != nil {
		gate.nativeSessionID, gate.hasNativeSessionID = *r.snapshot.NativeSessionID, true
	}
	if r.mailboxDeliveryMode != nil {
		gate.mailboxDeliveryMode, gate.hasMailboxDeliveryMode = *r.mailboxDeliveryMode, true
	}
	_, _, gate.hasPostToolBatchSteer = r.pendingHookSteering("PostToolBatch")
	return gate
}

// drainNeedsLock is whether a mailbox drain for hookEvent must take the relay
// lock, as opposed to being answered empty from the gate.
func drainNeedsLock(gate *drainGateSnapshot, hookEvent string, conversationID *string) bool {
	if (hookEvent != "PostToolUse" && hookEvent != "PostToolBatch") || gate.harnessTurns == HarnessTurnPolicyAntigravity {
		return true
	}
	if gate.checkpointCutOrClosing {
		return false
	}
	if conversationID != nil && *conversationID != "" && gate.hasNativeSessionID && *conversationID != gate.nativeSessionID {
		return false
	}
	if gate.acpStealsWakePending ||
		(hookEvent == "PostToolUse" && !(gate.hasMailboxDeliveryMode && gate.mailboxDeliveryMode == core.MailboxDeliveryModeToolBoundary)) {
		return false
	}
	if gate.hasActiveLease {
		return true
	}
	if hookEvent == "PostToolUse" {
		if gate.reserveCodexSteerable {
			return gate.hasPendingNonSteerable
		}
		if gate.reserveCodexParent {
			return gate.hasPendingNonParent
		}
		return gate.hasPendingAny
	}
	return gate.hasPendingAny || gate.hasPostToolBatchSteer
}
