// Port of the tests in mj-worker/src/relay/view.rs.

package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func init() {
	// Rust asserts the published gate in debug builds; the tests audit every
	// release that was not marked dirty.
	drainGateAudit = true
}

func drainGateEmpty() drainGateSnapshot {
	return drainGateSnapshot{
		harnessTurns:           HarnessTurnPolicyCodexAdapter,
		nativeSessionID:        "native",
		hasNativeSessionID:     true,
		mailboxDeliveryMode:    core.MailboxDeliveryModeToolBoundary,
		hasMailboxDeliveryMode: true,
	}
}

func TestDrainGateDecidesHookEligibility(t *testing.T) {
	check := func(gate *drainGateSnapshot, hookEvent string, conversationID *string, want bool) {
		t.Helper()
		if got := drainNeedsLock(gate, hookEvent, conversationID); got != want {
			t.Fatalf("drainNeedsLock(%+v, %q, %v) = %v, want %v", *gate, hookEvent, conversationID, got, want)
		}
	}
	other := "other"
	gate := drainGateEmpty()
	check(&gate, "PostToolUse", nil, false)
	check(&gate, "invalid", nil, true)
	gate.harnessTurns = HarnessTurnPolicyAntigravity
	check(&gate, "PostToolBatch", &other, true)
	gate.harnessTurns = HarnessTurnPolicyCodexAdapter
	gate.hasActiveLease = true
	check(&gate, "PostToolUse", nil, true)
	check(&gate, "PostToolUse", &other, false)
	gate.acpStealsWakePending = true
	check(&gate, "PostToolBatch", nil, false)
	gate.acpStealsWakePending = false
	gate.hasMailboxDeliveryMode = false
	check(&gate, "PostToolUse", nil, false)
	gate.mailboxDeliveryMode, gate.hasMailboxDeliveryMode = core.MailboxDeliveryModeToolBoundary, true
	gate.hasActiveLease = false
	gate.hasPendingAny = true
	gate.reserveCodexParent = true
	check(&gate, "PostToolUse", nil, false)
	check(&gate, "PostToolBatch", nil, true)
	gate.hasPendingNonParent = true
	check(&gate, "PostToolUse", nil, true)
	gate.hasPendingAny = false
	gate.hasPendingNonParent = false
	gate.hasPostToolBatchSteer = true
	check(&gate, "PostToolUse", nil, false)
	check(&gate, "PostToolBatch", nil, true)
}

func TestDrainGateGuardPublishesOnlyChanges(t *testing.T) {
	temp := t.TempDir()
	relay := NewRelayCell(rtMust(DurableRelayOpen(temp, "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")))
	before := relay.publishedDrainGate()
	relay.Lock().Unlock()
	if relay.publishedDrainGate() != before {
		t.Fatal("releasing an unchanged relay must keep the published gate")
	}
	{
		guard := relay.Lock()
		_, err := guard.RecordObservation(core.RelayObservationSessionUpdate{Update: journalTestTextChunk("buffered")})
		rtNoErr(err)
		if guard.drainGateDirty {
			t.Fatal("buffering text must not mark the gate dirty")
		}
		guard.Unlock()
	}
	if relay.publishedDrainGate() != before {
		t.Fatal("buffered text must keep the published gate")
	}
	guard := relay.Lock()
	guard.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	guard.Unlock()
	if relay.publishedDrainGate() == before {
		t.Fatal("releasing a changed relay must publish a new gate")
	}
	if !drainNeedsLock(relay.publishedDrainGate(), "PostToolBatch", nil) {
		t.Fatal("an Antigravity relay's drain needs the lock")
	}
}

func TestSpoilingALiveCheckpointCutPublishesTheDrainGate(t *testing.T) {
	temp := t.TempDir()
	inner := rtMust(DurableRelayOpen(temp, "018f9dd2-a3b4-7c8d-9000-123456789abc", "test"))
	inner.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	payload, refusal, err := inner.submitCommand("mailbox-deliver-1", core.RelayCommandDeliverMailboxEvent{
		Event: core.MailboxEvent{
			Key:         "k1",
			Source:      "peer",
			Wake:        false,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyPlainText{Text: "hello"},
		},
	})
	if err != nil || refusal != nil || payload == nil {
		t.Fatalf("submit: %#v, %v, %v", payload, refusal, err)
	}
	readyCheckpoint(inner, "barrier-1")
	relay := NewRelayCell(inner)
	if drainNeedsLock(relay.publishedDrainGate(), "PostToolUse", nil) {
		t.Fatal("ready checkpoint cut suppresses tool-boundary drain")
	}
	guard := relay.Lock()
	rtNoErr(guard.spoilCheckpointCut())
	guard.Unlock()
	if !drainNeedsLock(relay.publishedDrainGate(), "PostToolUse", nil) {
		t.Fatal("spoiling the ready cut must refresh the published drain gate immediately")
	}
}
