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

func TestEc2ReplacementWakeReconnectKeepsRetryAndStopCancels(t *testing.T) {
	started := make(chan bool, 2)
	w := newEc2ReplacementWakes(context.Background(), 30*time.Millisecond, func(_ context.Context, _ string, hint bool) { started <- hint })
	w.unreachable("host")
	w.scheduleRetry("host", 70*time.Millisecond, false)
	w.reconnected("host")
	select {
	case <-started:
		t.Fatal("debounce was not cancelled")
	case <-time.After(45 * time.Millisecond):
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("retry was cancelled by reconnect")
	}
	w.scheduleRetry("host", 30*time.Millisecond, false)
	w.stop()
	select {
	case <-started:
		t.Fatal("retry ran after stop")
	case <-time.After(60 * time.Millisecond):
	}
}

func TestEc2ReplacementWakeRetryPreservesHintAndMergesPending(t *testing.T) {
	started := make(chan bool, 3)
	release := make(chan struct{})
	w := newEc2ReplacementWakes(context.Background(), time.Hour, func(ctx context.Context, _ string, hint bool) {
		started <- hint
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	defer w.stop()
	w.scheduleRetry("first", time.Millisecond, true)
	select {
	case hint := <-started:
		if !hint {
			t.Fatal("retry lost hint")
		}
	case <-time.After(time.Second):
		t.Fatal("retry missing")
	}
	release <- struct{}{}
	w.wake("second", false)
	if <-started {
		t.Fatal("unexpected hint")
	}
	w.wake("second", false)
	w.scheduleRetry("second", time.Hour, true)
	w.mu.Lock()
	target := w.operations["second"]
	scheduled := target.retryTimer != nil
	w.mu.Unlock()
	if scheduled {
		t.Fatal("queued wake acquired redundant retry timer")
	}
	release <- struct{}{}
	select {
	case hint := <-started:
		if !hint {
			t.Fatal("queued wake lost retry hint")
		}
	case <-time.After(time.Second):
		t.Fatal("queued wake missing")
	}
}
