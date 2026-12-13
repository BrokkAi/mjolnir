package daemon

import (
	"context"
	"testing"
	"time"
)

func TestEc2ReplacementWakeSerializesAndRetainsHint(t *testing.T) {
	started := make(chan bool, 2)
	release := make(chan struct{})
	w := newEc2ReplacementWakes(context.Background(), time.Hour, func(ctx context.Context, _ string, hint bool) {
		started <- hint
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	defer w.stop()
	w.wake("host", false)
	if <-started {
		t.Fatal("first wake unexpectedly carried a hint")
	}
	w.wake("host", true)
	select {
	case <-started:
		t.Fatal("same target ran concurrently")
	default:
	}
	release <- struct{}{}
	if !<-started {
		t.Fatal("pending spot hint was lost")
	}
}

func TestEc2ReplacementWakeReconnectCancelsDebounce(t *testing.T) {
	started := make(chan bool, 1)
	w := newEc2ReplacementWakes(context.Background(), 40*time.Millisecond, func(_ context.Context, _ string, hint bool) { started <- hint })
	defer w.stop()
	w.unreachable("host")
	w.reconnected("host")
	select {
	case <-started:
		t.Fatal("reconnected target ran")
	case <-time.After(100 * time.Millisecond):
	}
	w.unreachable("host")
	select {
	case hint := <-started:
		if hint {
			t.Fatal("unreachable wake carried a hint")
		}
	case <-time.After(time.Second):
		t.Fatal("unreachable wake was lost")
	}
}

func TestEc2ReplacementWakeHintReplacesDebounceWithRecheck(t *testing.T) {
	started := make(chan bool, 2)
	w := newEc2ReplacementWakes(context.Background(), time.Hour, func(_ context.Context, _ string, hint bool) {
		started <- hint
	})
	defer w.stop()
	w.unreachable("host")
	w.wake("host", true)
	if !<-started {
		t.Fatal("spot hint was not delivered")
	}
	w.schedule("host", time.Millisecond)
	select {
	case hint := <-started:
		if hint {
			t.Fatal("recheck retained an already delivered hint")
		}
	case <-time.After(time.Second):
		t.Fatal("the original debounce prevented the recheck")
	}
}
