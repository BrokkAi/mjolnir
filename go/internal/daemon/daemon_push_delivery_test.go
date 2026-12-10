package daemon

import (
	"context"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPushEligibilityInputs(t *testing.T) {
	same := func(a, b wiretypes.RuntimeProjection) bool {
		return reflect.DeepEqual(pushEligibilityOf(&a), pushEligibilityOf(&b))
	}
	var before wiretypes.RuntimeProjection
	after := before
	after.Revision++
	if !same(before, after) {
		t.Fatal("revision alone changed eligibility")
	}
	after.Metadata.OperatorPresence.Away = true
	if same(before, after) {
		t.Fatal("presence change missed")
	}
	after = before
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	after.Metadata.NotificationCards = &cards
	if same(before, after) {
		t.Fatal("nil card map change missed")
	}
	before = after
	after.Metadata.SessionAttention.Insert("unrelated", core.SessionAttentionUnknown)
	if !same(before, after) {
		t.Fatal("unrelated session attention invalidated eligibility")
	}
	title := "renamed"
	after.Records.Insert("unrelated", core.SessionRecord{SessionTitleOverride: &title})
	if !same(before, after) {
		t.Fatal("unrelated record change invalidated eligibility")
	}
	withDecision := before
	withDecision.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: "session", Headline: "choose"})
	if same(before, withDecision) {
		t.Fatal("decision card change missed")
	}
	renamed := withDecision
	renamed.Records.Insert("session", core.SessionRecord{SessionTitleOverride: &title})
	if !same(withDecision, renamed) {
		t.Fatal("card session rename invalidated eligibility")
	}
	ignored := renamed
	ignored.Records.Insert("session", core.SessionRecord{SessionTitleOverride: &title, NotificationsIgnored: true})
	if same(renamed, ignored) {
		t.Fatal("NotificationsIgnored toggle missed for card session")
	}
	unavailable := withDecision
	unavailable.Metadata.SessionAttention.Insert("session", core.SessionAttentionUnreachable)
	if same(withDecision, unavailable) {
		t.Fatal("card session attention change missed")
	}
}

func TestPushDeliveryRunWakesOnEligibility(t *testing.T) {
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
	var active atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- pushDeliveryRunWith(ctx, state, func(p *wiretypes.RuntimeProjection) ([]store.PushDelivery, *int64, bool, error) {
			calls <- *p
			return nil, nil, active.Load(), nil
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
	active.Store(true)
	if err := store.PushSubscribe(subscription); err != nil {
		t.Fatal(err)
	}
	next()
	// The next claim must see the new presence even after an unrelated revision.
	state.publishRevision()
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.controller().State.OperatorPresence.Away = true
	})
	state.publishRevision()
	if p := next(); !p.Metadata.OperatorPresence.Away {
		t.Fatal("unrelated revision triggered a claim")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
