// Port of the tests of mj-cli/src/dashboard/summary_reads.rs.

package cli

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// liveSummaryReadTasks counts the goroutines the summary-read spawners are
// running. It is the Go counterpart of Rust's `Arc::strong_count` on the
// permits: every queued read task holds one reference to the semaphore for
// as long as it lives, and so is a goroutine inside its spawner here.
func liveSummaryReadTasks() int {
	buffer := make([]byte, 1<<20)
	for {
		written := runtime.Stack(buffer, true)
		if written < len(buffer) {
			buffer = buffer[:written]
			break
		}
		buffer = make([]byte, 2*len(buffer))
	}
	count := 0
	for _, stack := range strings.Split(string(buffer), "\n\n") {
		if strings.Contains(stack, "cli.spawnStoredSessionSummary") || strings.Contains(stack, "cli.spawnNotificationMessageRead") {
			count++
		}
	}
	return count
}

func TestLeavingAFamilyCancelsQueuedReadsAndRejectsPreviousVisits(t *testing.T) {
	reads := newSummaryReads()
	// Hold all network admission while a large family queues its reads.
	// Cancelled tasks must disappear without ever consulting a daemon.
	for range cap(reads.permits) {
		reads.permits <- struct{}{}
	}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	wanted := map[string]uint64{}
	for id := range 1200 {
		wanted[fmt.Sprintf("child-%d", id)] = 0
	}
	item := tui.NotificationReadRequest{
		SessionID:         "notification",
		Source:            tui.NotificationReadSourceItem{Value: "outside-tail"},
		SelectionRevision: 1,
	}
	skipWhileUnported(t, "spawnStoredSessionSummary and spawnNotificationMessageRead (cli-io unit)", func() {
		reads.reconcile(wanted, &item, updates)
	})
	oldItem := reads.reads[readKeyMessage{request: item}].generation
	old := reads.reads[readKeySummary{id: "child-0"}].generation
	// Let every queued read reach its wait for a permit, which is what
	// tokio::task::yield_now lets the spawned tasks do.
	started := time.Now()
	for liveSummaryReadTasks() != 1201 {
		if time.Since(started) > 10*time.Second {
			t.Fatalf("%d of 1201 queued reads are waiting for a permit", liveSummaryReadTasks())
		}
		time.Sleep(time.Millisecond)
	}
	if removed := reads.reconcile(map[string]uint64{}, nil, updates); len(removed) != 1200 {
		t.Fatalf("leaving cancelled %d summary reads, want 1200", len(removed))
	}
	revisited := item
	revisited.SelectionRevision = 2
	reads.reconcile(map[string]uint64{"child-0": 0}, &revisited, updates)
	currentItem := reads.reads[readKeyMessage{request: revisited}].generation
	if reads.finishItem(item, oldItem) {
		t.Fatal("a previous visit finished the old item")
	}
	if reads.finishItem(revisited, oldItem) {
		t.Fatal("a previous visit finished the revisited item")
	}
	if !reads.finishItem(revisited, currentItem) {
		t.Fatal("the current visit could not finish the revisited item")
	}
	current := reads.reads[readKeySummary{id: "child-0"}].generation
	if reads.finish("child-0", old) {
		t.Fatal("a previous visit cannot finish the new read")
	}
	if !reads.finish("child-0", current) {
		t.Fatal("the current visit could not finish the new read")
	}
	// Only the owner and the held permits may retain the semaphore: every
	// task of the cancelled family is gone.
	deadline := time.Now().Add(2 * time.Second)
	for liveSummaryReadTasks() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("leaving a family must cancel its queued network work: %d reads remain", liveSummaryReadTasks())
		}
		time.Sleep(time.Millisecond)
	}
	if update, ok, _ := updates.TryRecv(); ok {
		t.Fatalf("a cancelled read answered: %+v", update)
	}
	for range cap(reads.permits) {
		<-reads.permits
	}
}
