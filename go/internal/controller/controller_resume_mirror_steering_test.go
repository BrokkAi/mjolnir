package controller

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The retained-parent repair reads the steering state the projection recorded
// for exactly the frontier it restores, and falls back to the older recovery
// copy when the state is at another frontier. A mirror restore that settles
// commands moves the frontier, so it advances the steering state with them.
func TestMirrorRestoreKeepsTheSteeringStateAtTheFrontier(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_STEERING_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	prepare := func(t *testing.T, id string, cut uint64) {
		t.Helper()
		queue := []core.CanonicalQueuedPrompt{}
		active := "first"
		before, err := store.LoadSessionSteering(id)
		requireNoError(t, err)
		if before == nil || before.ThroughOrdinal != cut {
			t.Fatalf("fixture: steering state %+v, want one at the cut %d", before, cut)
		}
		_, err = prepareMirrorCanonicalWithFields(id, core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &queue, ActivePromptID: &active}, false)
		requireNoError(t, err)
	}
	setup := func(t *testing.T, id string) {
		t.Helper()
		state := core.NewStateState()
		state.Sessions.Insert(id, store.CheckpointTestSession(id))
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		requireNoError(t, store.SaveMaterializedSession(&projection))
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "first", Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "first", StartedAtMs: 101})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "held-prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("later")}, CreatedAtMs: 102})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "steer", Command: core.RelayCommandSteer{ActivePromptID: "first", QueuedPromptID: "held-prompt"}, CreatedAtMs: 103})
	}
	frontier := func(t *testing.T, id string) *store.ProjectedSteering {
		t.Helper()
		materialized, err := store.LoadMaterializedSession(id)
		requireNoError(t, err)
		steering, err := store.LoadSessionSteering(id)
		requireNoError(t, err)
		if steering == nil || steering.ThroughOrdinal != materialized.AppliedEventOrdinal || steering.ThroughDigest != materialized.AppliedEventDigest {
			t.Fatalf("steering state %+v is not at the frontier %d %s", steering, materialized.AppliedEventOrdinal, materialized.AppliedEventDigest)
		}
		return steering
	}

	t.Run("resolved steering and an open shell", func(t *testing.T) {
		const id = "steering-resolved"
		setup(t, id)
		mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "steer", StartedAtMs: 104})
		command := core.RelayCommandKindSteer
		mirrorCanonicalProject(t, id, core.RelayObservationCommandRejected{CommandID: "steer", Command: command, Message: "refused"})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{CommandID: "first", Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn"}})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "shell", Command: core.RelayCommandRunUserShell{Command: "sleep 60"}, CreatedAtMs: 105})
		cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "shell", StartedAtMs: 106})
		prepare(t, id, cut)
		steering := frontier(t, id)
		if steering.Steering == nil || steering.Steering.Status != core.SteeringStatusFailed {
			t.Fatalf("steering = %+v, want the resolved (failed) steer kept", steering.Steering)
		}
		recovered, _, err := currentParentProjection(id, parentRecoveryCopy{}, true, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if recovered.UncertainSteering != nil {
			t.Fatalf("a resolved steer holds %+v", recovered.UncertainSteering)
		}
	})

	t.Run("open steer in an active turn", func(t *testing.T) {
		const id = "steering-open"
		setup(t, id)
		cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "steer", StartedAtMs: 104})
		prepare(t, id, cut)
		steering := frontier(t, id)
		if steering.Steering == nil || steering.Steering.CommandID != "steer" || steering.Steering.Status != core.SteeringStatusUnconfirmed {
			t.Fatalf("steering = %+v, want the interrupted steer unconfirmed", steering.Steering)
		}
		recovered, _, err := currentParentProjection(id, parentRecoveryCopy{}, true, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if hold := recovered.UncertainSteering; hold == nil || hold.CommandID != "steer" || hold.QueuedPromptID != "held-prompt" {
			t.Fatalf("hold = %+v, want the steer's queued prompt held", hold)
		}
	})
}
