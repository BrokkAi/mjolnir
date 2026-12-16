// Port of tick_reads_pipeline_without_lifecycle_guardian_consumption_and_retry_ack_gc
// of mj-session-runtime/src/session_manager/tests.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestTickReadsPipelineWithoutLifecycleGuardianConsumptionAndRetryAckGc(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_PIPELINED_TICK_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: durable}
	calls := &relayCallLog{}
	relayClient, peer := relayRecordingPeer(t, relay, nil, calls)
	target := LeasedRelayTarget(root)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectCalls := func(want ...string) {
		t.Helper()
		if got := calls.snapshot(); !slices.Equal(got, want) {
			t.Fatalf("relay calls %v, want %v", got, want)
		}
		calls.clear()
	}
	if !calls.contains("acknowledge") {
		t.Fatalf("attaching did not acknowledge: %v", calls.snapshot())
	}
	calls.clear()
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	expectCalls("history_requests", "attach")
	if _, err := connection.syncReads(ctx, &GuardianReadActor{}, false); err != nil {
		t.Fatal(err)
	}
	expectCalls("history_requests", "attach", "guardian_requests")
	read, err := connection.syncReads(ctx, &GuardianReadActor{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if read.CPUReply == nil {
		t.Fatal("the CPU usage was asked for and not read")
	}
	expectCalls("history_requests", "attach", "guardian_requests", "cpu_usage")
	connection.lastAckSent = nil
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	expectCalls("history_requests", "attach", "acknowledge")
	stale := time.Now().Add(-61 * time.Second)
	connection.lastAckSent = &stale
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	expectCalls("history_requests", "attach", "acknowledge")
	relay.mu.Lock()
	_, err = durable.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2})
	relay.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	if !calls.contains("acknowledge") {
		t.Fatalf("a new event was not acknowledged: %v", calls.snapshot())
	}
	connection.Close()
	<-peer
}
