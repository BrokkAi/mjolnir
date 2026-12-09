package async

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func mpscTestWait(t *testing.T, what string, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A sender waiting for room wakes the moment the receiver takes a value, on
// either receive path and with no polling, and a receiver that selects on
// Ready takes what Ready announced. Close leaves queued values receivable, and
// Ready then reports closed only once they are gone.
func TestMpscReadyAndTryRecvWakeSendersAndSurviveClose(t *testing.T) {
	tx, rx := NewMpsc[int](1)
	if err := tx.TrySend(1); err != nil {
		t.Fatal(err)
	}
	for _, take := range []struct {
		name string
		do   func() int
	}{
		{"TryRecv", func() int {
			value, ok, _ := rx.TryRecv()
			if !ok {
				t.Fatal("TryRecv found nothing")
			}
			return value
		}},
		{"Recv", func() int {
			value, ok := rx.Recv(t.Context())
			if !ok {
				t.Fatal("Recv found nothing")
			}
			return value
		}},
	} {
		sent := make(chan error, 1)
		go func() { sent <- tx.Send(t.Context(), 2) }()
		select {
		case err := <-sent:
			t.Fatalf("%s: send returned %v on a full channel", take.name, err)
		case <-time.After(50 * time.Millisecond):
		}
		// The channel is full, so Ready is already closed.
		mpscTestWait(t, take.name+" ready", rx.Ready())
		take.do()
		select {
		case err := <-sent:
			if err != nil {
				t.Fatalf("%s: send failed: %v", take.name, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the waiting sender was not woken", take.name)
		}
		if err := tx.TrySend(1); !errors.Is(err, ErrChannelFull) {
			t.Fatalf("%s: TrySend on a full channel: %v", take.name, err)
		}
		if value, ok, _ := rx.TryRecv(); !ok || value != 2 {
			t.Fatalf("%s: queued %d, %v", take.name, value, ok)
		}
		if err := tx.TrySend(1); err != nil {
			t.Fatal(err)
		}
	}

	// An empty channel is not ready until a value arrives.
	rx.TryRecv()
	ready := rx.Ready()
	select {
	case <-ready:
		t.Fatal("an empty open channel is ready")
	default:
	}
	if err := tx.TrySend(7); err != nil {
		t.Fatal(err)
	}
	mpscTestWait(t, "ready after send", ready)

	rx.Close()
	if err := tx.TrySend(8); !errors.Is(err, ErrChannelClosed) {
		t.Fatalf("send after Close: %v", err)
	}
	if value, ok, closed := rx.TryRecv(); !ok || closed || value != 7 {
		t.Fatalf("queued value after Close: %d, ok %v, closed %v", value, ok, closed)
	}
	if _, ok, closed := rx.TryRecv(); ok || !closed {
		t.Fatalf("closed and drained: ok %v, closed %v", ok, closed)
	}
	mpscTestWait(t, "ready once closed and drained", rx.Ready())
	if _, ok := rx.Recv(t.Context()); ok {
		t.Fatal("Recv on a closed, drained channel returned a value")
	}
}

// Drop discards everything queued, even after Close, and a permit that sends
// after the receiver went away is refused the same way: every value reaches
// onDrop outside the lock (onDrop asks the sender, which takes the lock), with
// more than 64 KiB in flight and senders blocked on a full channel.
func TestMpscDropDrainsQueuedAndLateValuesThroughOnDropOutsideTheLock(t *testing.T) {
	const capacity = 256
	payload := bytes.Repeat([]byte{'x'}, 512)
	var (
		mu      sync.Mutex
		dropped int
		bytesIn int
		tx      MpscSender[[]byte]
	)
	var rx *MpscReceiver[[]byte]
	tx, rx = NewMpscWithDrop(capacity, func(value []byte) {
		if !tx.IsClosed() {
			t.Error("onDrop ran before the channel closed")
		}
		mu.Lock()
		dropped++
		bytesIn += len(value)
		mu.Unlock()
	})

	// Fill the queue (capacity/2 values) and hold the rest as permits.
	for range capacity / 2 {
		if err := tx.TrySend(payload); err != nil {
			t.Fatal(err)
		}
	}
	permits := make([]*MpscPermit[[]byte], 0, capacity/2)
	for range capacity / 2 {
		permit, ok := tx.TryReserve()
		if !ok {
			t.Fatal("TryReserve failed with room")
		}
		permits = append(permits, permit)
	}
	if got := tx.AvailableCapacity(); got != 0 {
		t.Fatalf("available capacity %d, want 0", got)
	}
	if _, ok := tx.TryReserve(); ok {
		t.Fatal("TryReserve succeeded on a full channel")
	}
	blocked := make(chan error, 4)
	for range cap(blocked) {
		go func() { blocked <- tx.Send(t.Context(), payload) }()
	}
	time.Sleep(50 * time.Millisecond)

	rx.Close()
	// Blocked senders wake and fail; Close alone drops nothing.
	for range cap(blocked) {
		if err := <-blocked; !errors.Is(err, ErrChannelClosed) {
			t.Fatalf("blocked send after Close: %v", err)
		}
	}
	mu.Lock()
	if dropped != 0 {
		t.Fatalf("Close dropped %d values", dropped)
	}
	mu.Unlock()
	if rx.Len() != capacity/2 {
		t.Fatalf("queued after Close: %d", rx.Len())
	}

	rx.Drop()
	rx.Drop()
	if rx.Len() != 0 {
		t.Fatalf("queued after Drop: %d", rx.Len())
	}
	// Half the permits send after the drop, half give their slot back.
	for index, permit := range permits {
		if index%2 == 0 {
			permit.Send(payload)
		} else {
			permit.Drop()
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := capacity/2 + capacity/4
	if dropped != want || bytesIn != want*len(payload) || bytesIn <= 64*1024 {
		t.Fatalf("onDrop saw %d values, %d bytes; want %d values, over 64 KiB", dropped, bytesIn, want)
	}
	if got := tx.AvailableCapacity(); got != capacity {
		t.Fatalf("available capacity %d after everything was dropped", got)
	}
}

func mpscTestPanics(t *testing.T, name string, call func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s did not panic", name)
		}
	}()
	call()
}

// A channel without a buffer, or a permit used twice, would deadlock or
// overfill the channel, so both fail at once.
func TestMpscRefusesZeroCapacityAndPermitReuse(t *testing.T) {
	mpscTestPanics(t, "NewMpsc(0)", func() { NewMpsc[int](0) })
	mpscTestPanics(t, "NewMpscWithDrop(-1)", func() { NewMpscWithDrop[int](-1, nil) })
	// Each case uses a fresh channel; a panic must leave the channel usable.
	for name, use := range map[string]func(*MpscPermit[int]){
		"Send then Send": func(p *MpscPermit[int]) { p.Send(0); p.Send(1) },
		"Send then Drop": func(p *MpscPermit[int]) { p.Send(0); p.Drop() },
		"Drop then Send": func(p *MpscPermit[int]) { p.Drop(); p.Send(1) },
		"Drop then Drop": func(p *MpscPermit[int]) { p.Drop(); p.Drop() },
	} {
		tx, _ := NewMpsc[int](1)
		permit, err := tx.Reserve(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		mpscTestPanics(t, name, func() { use(permit) })
		// The slot was given back once, not twice: after one send (the
		// permit's own, or this TrySend) the capacity-1 channel is full, and a
		// double release would let another value in.
		if sent := tx.TrySend(0); (sent != nil) != strings.HasPrefix(name, "Send") {
			t.Errorf("%s: TrySend afterwards: %v", name, sent)
		}
		if err := tx.TrySend(1); !errors.Is(err, ErrChannelFull) {
			t.Errorf("%s: the channel overfilled: %v", name, err)
		}
	}
}

// Sending and receiving while room and items exist must not allocate
// notification channels on the hot path.
func TestMpscUncontendedSendRecvAllocatesNothing(t *testing.T) {
	tx, rx := NewMpsc[int](8)
	ctx := context.Background()
	allocs := testing.AllocsPerRun(100, func() {
		if err := tx.TrySend(1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Send(ctx, 2); err != nil {
			t.Fatal(err)
		}
		<-rx.Ready()
		if v, ok, _ := rx.TryRecv(); !ok || v != 1 {
			t.Fatalf("TryRecv = %d, %v", v, ok)
		}
		if v, ok := rx.Recv(ctx); !ok || v != 2 {
			t.Fatalf("Recv = %d, %v", v, ok)
		}
	})
	if allocs != 0 {
		t.Fatalf("uncontended send/recv allocated %.1f times per run, want 0", allocs)
	}
}
