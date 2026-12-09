// Tests of mj-daemon/src/pollers/feed.rs's `daemonfeed.FeedSource for watch::Receiver`
// (Rust has none): the receiver must read each publication once, must not
// lose one to a cancelled wait, and must see its sender go away.

package daemon

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
)

func TestAWatchFeedReadsEachPublicationOnceAndLosesNoneToACancelledWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := async.NewWatchCell(0)
		source := daemonfeed.NewWatchSource(watch)
		feed := daemonfeed.NewFeed[int](source)

		// The value the source was made over is seen already.
		if value, ok := source.PollNow(); ok {
			t.Fatalf("the initial value is unseen: %d", value)
		}
		published := make(chan int)
		go func() {
			time.Sleep(time.Second)
			watch.SendReplace(1)
			published <- 1
		}()
		value, ok := feed.Wait(context.Background())
		if !ok || value != 1 {
			t.Fatalf("wait = %d, %v; want 1", value, ok)
		}
		<-published
		if value, ok := source.PollNow(); ok {
			t.Fatalf("a read publication is read again: %d", value)
		}

		// A wait that loses the race must not drop a publication.
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if value, ok := source.Wait(cancelled); ok {
			t.Fatalf("a cancelled wait returned %d", value)
		}
		watch.SendReplace(2)
		if value, ok := source.Wait(cancelled); !ok || value != 2 {
			t.Fatalf("a publication already there is returned even to a cancelled wait: %d, %v", value, ok)
		}
		watch.SendReplace(3)
		if value, ok := source.PollNow(); !ok || value != 3 {
			t.Fatalf("poll = %d, %v; want 3", value, ok)
		}

		// A value marked changed is read again.
		source.MarkChanged()
		if value, ok := source.PollNow(); !ok || value != 3 {
			t.Fatalf("poll after mark_changed = %d, %v; want 3", value, ok)
		}
		if source.Borrow() != 3 {
			t.Fatalf("borrow = %d, want 3", source.Borrow())
		}

		// The sender going away ends the wait, and has_changed fails.
		if source.IsClosed() {
			t.Fatal("the watch is closed while its sender is alive")
		}
		watch.Close()
		if !source.IsClosed() {
			t.Fatal("the watch is open after its sender closed")
		}
		if value, ok := source.Wait(context.Background()); ok {
			t.Fatalf("a closed watch with nothing unseen waited and returned %d", value)
		}
		if feed.Accept(0, false) {
			t.Fatal("a closed feed accepted a message")
		}
		if feed.IsOpen() {
			t.Fatal("a closed feed stays open")
		}
	})
}
