package async

import (
	"errors"
	"testing"
)

// A value sent before the receiver dropped survives the drop: the sender
// raced the requester's cancellation but won, and the value is still
// there to take. A send after the drop fails instead.
func TestOneshotTryRecvAfterDropTakesSentValue(t *testing.T) {
	sender, receiver := NewOneshot[int]()
	if !sender.Send(7) {
		t.Fatal("send before drop must succeed")
	}
	receiver.Drop()
	value, pending, err := receiver.TryRecv()
	if err != nil || pending || value != 7 {
		t.Fatalf("TryRecv after drop = %d, pending %v, err %v; want the sent 7", value, pending, err)
	}

	sender2, receiver2 := NewOneshot[int]()
	receiver2.Drop()
	if sender2.Send(9) {
		t.Fatal("send after receiver drop must fail")
	}
	if _, pending, err := receiver2.TryRecv(); err != nil || !pending {
		t.Fatalf("TryRecv with a live sender = pending %v, err %v; want pending", pending, err)
	}

	sender3, receiver3 := NewOneshot[int]()
	sender3.Drop()
	if _, pending, err := receiver3.TryRecv(); pending || !errors.Is(err, ErrChannelClosed) {
		t.Fatalf("TryRecv after sender drop = pending %v, err %v; want channel closed", pending, err)
	}
}
