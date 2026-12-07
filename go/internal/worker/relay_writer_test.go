// Port of the tests in mj-worker/src/relay/writer.rs.

package worker

import (
	"testing"
	"time"
)

func writerTestRelay(t *testing.T) *RelayCell {
	t.Helper()
	relay := NewRelayCell(rtMust(DurableRelayOpen(t.TempDir(), "writer-test", "test")))
	t.Cleanup(relay.Close)
	return relay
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

func TestPauseOrdersWritesAndFalsePredicateDoesNotPause(t *testing.T) {
	relay := writerTestRelay(t)
	if relay.PauseIf(func(*DurableRelay) bool { return false }) != nil {
		t.Fatal("a false predicate must not pause the writer")
	}
	relay.Write(func(*DurableRelay) {})
	pause := relay.PauseIf(func(*DurableRelay) bool { return true })
	if pause == nil {
		t.Fatal("a true predicate pauses the writer")
	}
	ran := make(chan struct{})
	relay.WriteDetached(func(*DurableRelay) { close(ran) })
	select {
	case <-ran:
		t.Fatal("a write ran while the writer was paused")
	case <-time.After(50 * time.Millisecond):
	}
	pause.Release()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the write did not run once the pause was released")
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
