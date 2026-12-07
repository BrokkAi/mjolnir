// Port of the tests in mj-worker/src/relay/writer.rs.

package worker

import (
	"testing"
	"time"
)

// newTestRelayCell is NewRelayCell whose writer is joined when the test ends,
// before the temporary directory goes: Rust drops the cell with the test, and
// a synctest bubble does not outlive its goroutines.
func newTestRelayCell(t testing.TB, relay *DurableRelay) *RelayCell {
	t.Helper()
	cell := NewRelayCell(relay)
	t.Cleanup(cell.Close)
	return cell
}

func writerTestRelay(t *testing.T) *RelayCell {
	t.Helper()
	return newTestRelayCell(t, rtMust(DurableRelayOpen(t.TempDir(), "writer-test", "test")))
}

func TestWritePublishesBeforeReplyButReadDoesNotRelease(t *testing.T) {
	relay := writerTestRelay(t)
	releases := relay.Releases()
	before := releases.BorrowAndUpdate()
	relay.Read(func(*DurableRelay) {})
	if releases.BorrowAndUpdate() != before {
		t.Fatal("a read must not count as a release")
	}
	relay.Write(func(relay *DurableRelay) { relay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity) })
	if releases.BorrowAndUpdate() == before {
		t.Fatal("a write must be counted before it replies")
	}
	if relay.publishedDrainGate().harnessTurns != HarnessTurnPolicyAntigravity {
		t.Fatalf("drain gate harness turns = %v", relay.publishedDrainGate().harnessTurns)
	}
}

// Rust: blocked_writer_does_not_block_tokio_worker. A blocked writer parks
// only itself: other goroutines go on.
func TestBlockedWriterDoesNotBlockOtherGoroutines(t *testing.T) {
	relay := writerTestRelay(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	relay.WriteDetached(func(*DurableRelay) {
		close(entered)
		<-release
	})
	<-entered
	task := make(chan int, 1)
	go func() { task <- 42 }()
	select {
	case value := <-task:
		if value != 42 {
			t.Fatalf("task = %d", value)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("another goroutine was blocked by the writer")
	}
	close(release)
	relay.Read(func(*DurableRelay) {})
}
