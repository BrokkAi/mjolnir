package sessionruntime

import (
	"context"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func TestPanickedRelayActorIsNotReplacedForTheSameTarget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := reconcileTestTarget("sh")
	targetsTx, targetsRx := async.NewWatch([]sessiontypes.RelaySessionTarget{target})
	defer targetsTx.Close()
	updates, _ := CoalescedUpdateChannel()
	m := &sessionManager{
		ctx:            ctx,
		actors:         map[string]ActorRegistration{},
		tasks:          async.NewJoinSet[string](),
		desired:        TargetMap([]sessiontypes.RelaySessionTarget{target}),
		panickedActors: map[string]sessiontypes.RelaySessionTarget{},
		waiters:        map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]]{},
		targets:        targetsRx,
		updates:        updates,
	}
	defer func() {
		cancel()
		m.tasks.AbortAll()
		for !m.tasks.IsEmpty() {
			if _, ok := m.tasks.JoinNext(context.Background()); !ok {
				break
			}
		}
	}()
	abort := m.tasks.Spawn(ctx, func(context.Context) string {
		panic("relay actor boom")
	})
	registered := target
	m.actors["session-1"] = ActorRegistration{Target: &registered, Abort: abort}
	result, ok := m.tasks.JoinNext(ctx)
	if !ok || result.Err == nil {
		t.Fatalf("panicking actor result = %#v, %v; want panic", result, ok)
	}
	m.actorTaskEnded(result)
	if _, running := m.actors["session-1"]; running {
		t.Fatal("the panicked actor was immediately replaced for the same target")
	}
	if blocked, ok := m.panickedActors["session-1"]; !ok || !blocked.SameActorIdentity(&target) {
		t.Fatalf("panicked target = %#v, %v", blocked, ok)
	}

	m.reconcileToLatest([]sessiontypes.RelaySessionTarget{target})
	if _, running := m.actors["session-1"]; running {
		t.Fatal("a repeated reconciliation replaced the panicked actor")
	}
	if !m.tasks.IsEmpty() {
		t.Fatalf("tasks running = %d, want none", m.tasks.Len())
	}

	changed := reconcileTestTarget("relay-v2")
	m.reconcileToLatest([]sessiontypes.RelaySessionTarget{changed})
	if _, running := m.actors["session-1"]; !running {
		t.Fatal("a changed target did not start a replacement actor")
	}
	if _, blocked := m.panickedActors["session-1"]; blocked {
		t.Fatal("the panic remained after the target identity changed")
	}
}
