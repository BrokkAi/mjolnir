// Port of the tests of mj-cli/src/dashboard/read_receipts.rs.

package cli

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// expectReceipt checks one acknowledge or complete answer: the frontier to
// save now, or none (want nil).
func expectReceipt(t *testing.T, through uint64, ok bool, want *uint64) {
	t.Helper()
	if want == nil {
		if ok {
			t.Fatalf("started a save of %d, want none", through)
		}
		return
	}
	if !ok || through != *want {
		t.Fatalf("save %d, %v; want %d", through, ok, *want)
	}
}

func receiptOf(through uint64) *uint64 { return &through }

func TestIndependentSessionsSaveConcurrentlyAndUpdatesCoalesce(t *testing.T) {
	var receipts readReceipts
	through, ok := receipts.acknowledge("a", 3)
	expectReceipt(t, through, ok, receiptOf(3))
	through, ok = receipts.acknowledge("b", 8)
	expectReceipt(t, through, ok, receiptOf(8))
	through, ok = receipts.acknowledge("a", 5)
	expectReceipt(t, through, ok, nil)
	through, ok = receipts.acknowledge("a", 4)
	expectReceipt(t, through, ok, nil)
	through, ok = receipts.complete("a", 3, nil)
	expectReceipt(t, through, ok, receiptOf(5))
	through, ok = receipts.complete("b", 8, nil)
	expectReceipt(t, through, ok, nil)
	if !receipts.isSaving() {
		t.Fatal("a is still saving")
	}
	through, ok = receipts.complete("a", 5, nil)
	expectReceipt(t, through, ok, nil)
	if receipts.isSaving() {
		t.Fatal("nothing is saving")
	}
	through, ok = receipts.acknowledge("a", 4)
	expectReceipt(t, through, ok, nil)
}

func TestFailedSavesRetryBoundedlyAndRemainAvailableForShutdown(t *testing.T) {
	var receipts readReceipts
	through, ok := receipts.acknowledge("a", 3)
	expectReceipt(t, through, ok, receiptOf(3))
	through, ok = receipts.complete("a", 0, errors.New("offline"))
	expectReceipt(t, through, ok, receiptOf(3))
	through, ok = receipts.complete("a", 0, errors.New("offline"))
	expectReceipt(t, through, ok, nil)
	if receipts.isSaving() {
		t.Fatal("nothing is saving")
	}
	if failure := receipts.failures["a"]; failure != "offline" {
		t.Fatalf("failure %q, want offline", failure)
	}
	if retries, want := receipts.retryFailed(), []readReceiptRetry{{sessionID: "a", through: 3}}; !slices.Equal(retries, want) {
		t.Fatalf("retries %+v, want %+v", retries, want)
	}
	if !receipts.isSaving() {
		t.Fatal("the retry is saving")
	}
	through, ok = receipts.complete("a", 3, nil)
	expectReceipt(t, through, ok, nil)
	if len(receipts.failures) != 0 {
		t.Fatalf("failures %v, want none", receipts.failures)
	}
}

// Port of background_records_preserve_read_positions_without_resurrecting_sessions
// in mj-cli/src/dashboard/tests.rs.
func TestBackgroundRecordsPreserveReadPositionsWithoutResurrectingSessions(t *testing.T) {
	old := core.CollectSnapshotMap(maps.All(map[string]core.SessionRecord{
		"session-1": restLiveSession("session-1", "2026-09-19T00:00:00Z"),
	}))
	id := slices.Collect(old.Keys())[0]
	old.GetMut(id).ViewedThroughEventOrdinal = 8
	incoming := old
	incoming.GetMut(id).ViewedThroughEventOrdinal = 2
	preserveReadPositions(&incoming, old)
	if got := incoming.Index(id).ViewedThroughEventOrdinal; got != 8 {
		t.Fatalf("a stale frontier replaced the viewed one: %d, want 8", got)
	}
	incoming.GetMut(id).ViewedThroughEventOrdinal = 10
	preserveReadPositions(&incoming, old)
	if got := incoming.Index(id).ViewedThroughEventOrdinal; got != 10 {
		t.Fatalf("a newer frontier was lowered: %d, want 10", got)
	}
	incoming.Remove(id)
	preserveReadPositions(&incoming, old)
	if incoming.ContainsKey(id) {
		t.Fatal("a removed session was resurrected")
	}
}

func TestActivityReadResetsAndRejectsOldAcknowledgement(t *testing.T) {
	c := dashboardContext{dashboard: populatedDashboard()}
	c.setPriority(nil, &core.PriorityActivity{Incarnation: "old", HighWaterSeq: 10})
	sent := uint64(10)
	c.activityRead = receipt{saved: 8, desired: 10, inFlight: &sent}
	c.setPriority(nil, &core.PriorityActivity{Incarnation: "new", HighWaterSeq: 2})
	c.finishActivityRead(dashboardIoUpdateActivityRead{sent: &sent, through: 10})
	if c.activityRead != (receipt{}) {
		t.Fatalf("stale receipt: %+v", c.activityRead)
	}
}
