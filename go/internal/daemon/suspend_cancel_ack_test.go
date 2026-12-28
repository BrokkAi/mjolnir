package daemon

import (
	"context"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSuspendCancelAcknowledgement(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	for _, id := range []string{"phone", "lifecycle-or-move"} {
		t.Run(id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
			defer cancel()
			session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
			parkedMust(t, store.SaveSession(&session))
			state := testRuntimeStateFollowingStore(t)
			control := NewLifecycleControl()
			release := make(chan struct{})
			entered, work := closeTestEnteredWaiter(release)
			operation, err := state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindSuspend, nil, nil, &control, work)
			parkedMust(t, err)
			defer operation.Close()
			defer func() {
				close(release)
				parkedMust(t, operation.Changed(ctx))
			}()
			closeTestReceive(t, entered, "Suspend ownership")
			_, err = state.persistSuspensionIntent(ctx, id, &core.SuspendConsent{Interrupt: true}, nil, false, nil, core.CloseKindSuspend, &control)
			parkedMust(t, err)
			if id == "phone" {
				reply, answer := async.NewOneshot[server.ActionOutcome]()
				state.cancelPhoneAction(ctx, id, reply, nil, nil)
				outcome, err := answer.Recv(ctx)
				parkedMust(t, err)
				if _, ok := outcome.(server.ActionOutcomeAccepted); !ok {
					t.Fatalf("phone cancellation: %+v", outcome)
				}
			} else {
				outcome, err := state.cancelLifecycleOrDormantMove(ctx, id)
				parkedMust(t, err)
				if outcome != cancelLifecycleOutcomeCancelledActive {
					t.Fatalf("lifecycle cancellation: %v", outcome)
				}
			}
			// Completion must not get a chance to persist the veto for the caller.
			requested, err := store.LoadClosingCancelRequested(id)
			parkedMust(t, err)
			if !requested {
				t.Fatal("acknowledged Suspend cancellation without a durable veto")
			}
		})
	}
}
