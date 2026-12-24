package daemon

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPushDeliveryRunWakesOnStoreAndLagOnly(t *testing.T) {
	const child = "MJ_PUSH_DELIVERY_WAKE_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).Env(child, "1").Env("MJ_INSTANCE", "push-wake-test").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	calls := make(chan wiretypes.RuntimeProjection, 32)
	var snapshotLagged atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- pushDeliveryRunWith(ctx, state, func(p *wiretypes.RuntimeProjection) ([]store.PushDelivery, *int64, bool, error) {
			lagged := snapshotLagged.Load()
			calls <- *p
			return nil, nil, lagged, nil
		})
	}()
	next := func() wiretypes.RuntimeProjection {
		t.Helper()
		select {
		case p := <-calls:
			return p
		case err := <-done:
			t.Fatalf("delivery stopped: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return wiretypes.RuntimeProjection{}
	}
	// Recovery stores a wake permit, so the first pass is followed by one wake.
	next()
	next()
	state.publishRevision()
	subscription := store.Subscription{Endpoint: "https://push.example.com/device", Keys: store.SubscriptionKeys{P256dh: "key", Auth: "auth"}}
	if err := store.PushSubscribe(subscription, "fr"); err != nil {
		t.Fatal(err)
	}
	next()
	// Even with an enrolled device, unrelated revisions must stay off the loop
	// until a committed store wake (such as SetOperatorAway) arrives.
	state.publishRevision()
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.controller().State.OperatorPresence.Away = true
	})
	changed, err := store.SetOperatorAway(true, 0)
	if err != nil || !changed {
		t.Fatalf("SetOperatorAway(true) = (%v, %v), want (true, nil)", changed, err)
	}
	if p := next(); !p.Metadata.OperatorPresence.Away {
		t.Fatal("unrelated revision woke delivery with an enrolled device")
	}
	// While a due row disagreed with runtimeArg, the next revision wakes once.
	snapshotLagged.Store(true)
	store.Wake()
	next()
	snapshotLagged.Store(false)
	state.publishRevision()
	rev := next().Revision
	state.publishRevision()
	store.Wake()
	if got := next().Revision; got <= rev {
		t.Fatalf("expected revision to advance past %d after wake, got %d", rev, got)
	}
	select {
	case p := <-calls:
		t.Fatalf("unexpected extra claim at revision %d after lag cleared", p.Revision)
	default:
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
