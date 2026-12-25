package async

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
)

// wantCellChange checks what HasChanged answers.
func wantCellChange(t *testing.T, reader *WatchCellReader[int], want bool, wantErr error) {
	t.Helper()
	if changed, err := reader.HasChanged(); changed != want || !errors.Is(err, wantErr) {
		t.Fatalf("HasChanged = %v, %v; want %v, %v", changed, err, want, wantErr)
	}
}

// Each reader keeps its own place: a new one has seen the current value, a
// clone starts where its original is, and neither moves the other. Borrow
// leaves the place alone; BorrowAndUpdate and MarkChanged move it.
func TestWatchCellReadersKeepTheirOwnPlace(t *testing.T) {
	cell := NewWatchCell(1)
	first := cell.Reader()
	wantCellChange(t, first, false, nil)

	cell.SendReplace(2)
	late := cell.Reader()
	wantCellChange(t, late, false, nil)
	clone := first.Clone()
	wantCellChange(t, clone, true, nil)

	if got := first.Borrow(); got != 2 {
		t.Fatalf("Borrow = %d, want 2", got)
	}
	wantCellChange(t, first, true, nil)
	if got := first.BorrowAndUpdate(); got != 2 {
		t.Fatalf("BorrowAndUpdate = %d, want 2", got)
	}
	wantCellChange(t, first, false, nil)
	wantCellChange(t, clone, true, nil)

	// Marking twice still leaves one unseen value, not an earlier place.
	first.MarkChanged()
	first.MarkChanged()
	wantCellChange(t, first, true, nil)
	if err := first.Changed(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCellChange(t, first, false, nil)
	wantCellChange(t, late, false, nil)
}

// A value that is already unseen wins over a cancelled context and over the
// sending side being gone. Only a reader with nothing unseen gets an error,
// and the last value stays readable. WatchReceiver answers the same.
func TestWatchReadersDeliverAnUnseenValueBeforeCancellationOrClose(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	cell := NewWatchCell(0)
	sender, receiver := NewWatch(0)
	for _, watch := range []struct {
		name   string
		send   func(int) int
		close  func()
		reader interface {
			Changed(context.Context) error
			Borrow() int
		}
	}{
		{"WatchCell", cell.SendReplace, cell.Close, cell.Reader()},
		{"WatchSender", sender.SendReplace, sender.Close, receiver},
	} {
		t.Run(watch.name, func(t *testing.T) {
			if err := watch.reader.Changed(cancelled); !errors.Is(err, context.Canceled) {
				t.Fatalf("Changed with nothing unseen = %v, want context.Canceled", err)
			}
			watch.send(1)
			if err := watch.reader.Changed(cancelled); err != nil {
				t.Fatalf("Changed with an unseen value = %v", err)
			}
			watch.send(2)
			watch.close()
			if err := watch.reader.Changed(cancelled); err != nil {
				t.Fatalf("Changed with an unseen value after Close = %v", err)
			}
			if err := watch.reader.Changed(cancelled); !errors.Is(err, ErrChannelClosed) {
				t.Fatalf("Changed after the last value = %v, want ErrChannelClosed", err)
			}
			if got := watch.reader.Borrow(); got != 2 {
				t.Fatalf("Borrow after Close = %d, want 2", got)
			}
		})
	}
}

// A blocked Changed ends on a send, a cancellation or Close, and in each case
// leaves nothing behind in the cell, which is what lets a reader be dropped
// without releasing it.
func TestWatchCellReaderChangedWakesAndLeavesNothingInTheCell(t *testing.T) {
	for _, test := range []struct {
		name string
		wake func(cell *WatchCell[int], cancel context.CancelFunc)
		want error
	}{
		{"send", func(cell *WatchCell[int], _ context.CancelFunc) { cell.SendReplace(1) }, nil},
		{"cancel", func(_ *WatchCell[int], cancel context.CancelFunc) { cancel() }, context.Canceled},
		{"close", func(cell *WatchCell[int], _ context.CancelFunc) { cell.Close() }, ErrChannelClosed},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The cell is made outside the bubble, as a process-wide watch
			// is: the wait must still be durable inside it.
			cell := NewWatchCell(0)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reader := cell.Reader()
				ended := make(chan error, 1)
				go func() { ended <- reader.Changed(ctx) }()
				synctest.Wait()
				select {
				case err := <-ended:
					t.Fatalf("Changed returned %v before anything happened", err)
				default:
				}
				test.wake(cell, cancel)
				if err := <-ended; !errors.Is(err, test.want) {
					t.Fatalf("Changed = %v, want %v", err, test.want)
				}
			})
			if left := len(cell.subscribers); left != 0 {
				t.Fatalf("%d waits are still registered with the cell", left)
			}
		})
	}
}

// Readers that race a sender never miss its last value, and none of them
// reports the sender gone before reading it.
func TestWatchCellReadersNeverMissTheLastValue(t *testing.T) {
	const last = 2000
	cell := NewWatchCell(0)
	var readers sync.WaitGroup
	for range 8 {
		reader := cell.Reader()
		readers.Go(func() {
			seen := 0
			for {
				err := reader.Changed(t.Context())
				if errors.Is(err, ErrChannelClosed) {
					break
				}
				if err != nil {
					t.Error(err)
					return
				}
				value := reader.Borrow()
				if value < seen {
					t.Errorf("read %d after %d", value, seen)
				}
				seen = value
			}
			if seen != last {
				t.Errorf("the last value read was %d, want %d", seen, last)
			}
		})
	}
	for value := 1; value <= last; value++ {
		cell.SendReplace(value)
	}
	cell.Close()
	readers.Wait()
}

// WaitFor takes the current value at once, waits past values that do not
// satisfy it, marks what it looked at as seen, and fails as Changed does.
func TestWatchCellReaderWaitFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		atLeast := func(want int) func(int) bool { return func(value int) bool { return value >= want } }
		cell := NewWatchCell(1)
		reader := cell.Reader()
		if value, err := reader.WaitFor(t.Context(), atLeast(1)); value != 1 || err != nil {
			t.Fatalf("WaitFor on a value already there = %d, %v", value, err)
		}

		type answer struct {
			value int
			err   error
		}
		waitFor := func(ctx context.Context, want int) <-chan answer {
			answered := make(chan answer, 1)
			go func() {
				value, err := reader.WaitFor(ctx, atLeast(want))
				answered <- answer{value, err}
			}()
			synctest.Wait()
			return answered
		}
		answered := waitFor(t.Context(), 3)
		cell.SendReplace(2)
		synctest.Wait()
		select {
		case got := <-answered:
			t.Fatalf("WaitFor ended with %+v on a value it does not want", got)
		default:
		}
		cell.SendReplace(3)
		if got := <-answered; got != (answer{value: 3}) {
			t.Fatalf("WaitFor = %+v, want 3", got)
		}
		wantCellChange(t, reader, false, nil)

		ctx, cancel := context.WithCancel(t.Context())
		answered = waitFor(ctx, 9)
		cancel()
		if got := <-answered; got.value != 0 || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancelled WaitFor = %+v", got)
		}
		answered = waitFor(t.Context(), 9)
		cell.Close()
		if got := <-answered; got.value != 0 || !errors.Is(got.err, ErrChannelClosed) {
			t.Fatalf("WaitFor on a closed cell = %+v", got)
		}
		wantCellChange(t, reader, false, ErrChannelClosed)
	})
}
