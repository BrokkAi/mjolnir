package controller

import (
	"encoding/json"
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
	setup := func(t *testing.T, id string, collision bool) uint64 {
		t.Helper()
		state := core.NewStateState()
		state.Sessions.Insert(id, store.CheckpointTestSession(id))
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		requireNoError(t, store.SaveMaterializedSession(&projection))
		if collision {
			// A prior use of the ID left an immutable transcript item.
			mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "held-prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("prior")}, CreatedAtMs: 97})
			mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "held-prompt", StartedAtMs: 98})
			mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{CommandID: "held-prompt", Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn"}})
		}
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "first", Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "first", StartedAtMs: 101})
		mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "held-prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("later")}, CreatedAtMs: 102})
		return mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "steer", Command: core.RelayCommandSteer{ActivePromptID: "first", QueuedPromptID: "held-prompt"}, CreatedAtMs: 103})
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
		setup(t, id, false)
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
		recovered, _, err := currentParentProjection(id, parentRecoveryCopy{}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if recovered.UncertainSteering != nil {
			t.Fatalf("a resolved steer holds %+v", recovered.UncertainSteering)
		}
	})

	t.Run("open steer in an active turn", func(t *testing.T) {
		const id = "steering-open"
		setup(t, id, false)
		cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "steer", StartedAtMs: 104})
		prepare(t, id, cut)
		steering := frontier(t, id)
		if steering.Steering == nil || steering.Steering.CommandID != "steer" || steering.Steering.Status != core.SteeringStatusUnconfirmed {
			t.Fatalf("steering = %+v, want the interrupted steer unconfirmed", steering.Steering)
		}
		recovered, _, err := currentParentProjection(id, parentRecoveryCopy{}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if hold := recovered.UncertainSteering; hold == nil || hold.CommandID != "steer" || hold.QueuedPromptID != "held-prompt" {
			t.Fatalf("hold = %+v, want the steer's queued prompt held", hold)
		}
	})
	t.Run("acknowledgment after capture", func(t *testing.T) {
		const id = "steering-late-ack"
		setup(t, id, false)
		cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "steer", StartedAtMs: 104})
		active := "first"
		queue := []core.CanonicalQueuedPrompt{{
			CommandID: "held-prompt", QueuedAtMs: 102, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"later"}`)},
		}}
		held := core.CanonicalUncertainSteeringFrom(frontier(t, id).Steering)
		fields := core.SyncWorkerFields{
			Ordinal: cut, ActivePromptID: &active, QueuedPrompts: &queue,
			Steering: &core.SyncSteeringState{Uncertain: &held},
		}

		steer := core.RelayCommandKindSteer
		mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{
			CommandID: "steer", Command: &steer, Outcome: core.RelayCommandOutcomeSteered{QueuedCommandID: "held-prompt"},
		})
		current, err := store.LoadMaterializedSession(id)
		requireNoError(t, err)
		if len(current.QueuedPrompts) != 0 || frontier(t, id).Steering.Status != core.SteeringStatusApplied {
			t.Fatal("fixture: acknowledgment did not retire the hold and queued prompt")
		}

		result, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		canonical := &result.Canonical
		requireNoError(t, canonical.Validate())
		want := core.MirrorReplayCommandID("held-prompt")
		if hold := canonical.UncertainSteering; hold == nil || hold.CommandID != "steer" || hold.QueuedPromptID != want {
			t.Fatalf("hold = %+v, want the captured steer holding %q after acknowledgment", hold, want)
		}
		if held.QueuedPromptID != "held-prompt" {
			t.Fatalf("replay renamed the source capture to %q", held.QueuedPromptID)
		}
		for _, policy := range []checkpoint.QueueRestorePolicy{checkpoint.QueueRestorePolicyDefer, checkpoint.QueueRestorePolicyDiscard} {
			requireNoError(t, restoreArchiveProjection(t.Context(), id, canonical, nil, policy, false, nil, result.Results))
			installed := frontier(t, id).Steering
			if policy == checkpoint.QueueRestorePolicyDefer {
				if installed == nil || !installed.HoldsQueue() || installed.QueuedPromptID != want {
					t.Fatalf("deferred hold = %+v, want %q", installed, want)
				}
			} else if installed != nil {
				t.Fatalf("discard retained %+v", installed)
			}
			restoreProjectionAfterFailedResumeWithResults(id, canonical, true, result.Results)
			if restored := frontier(t, id).Steering; restored == nil || !restored.HoldsQueue() || restored.QueuedPromptID != want {
				t.Fatalf("rollback after %s restored %+v, want %q", policy, restored, want)
			}
		}
	})
	for _, name := range []string{"captured", "renamed", "legacy", "after-capture", "captured-empty", "missing"} {
		t.Run(name, func(t *testing.T) {
			id := "steering-" + name
			cut := setup(t, id, name == "renamed")
			queue := []core.CanonicalQueuedPrompt{
				{CommandID: "held-prompt", QueuedAtMs: 102, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"later"}`)}},
				{CommandID: "other", QueuedAtMs: 103, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"other"}`)}},
			}
			active := "first"
			fields := core.SyncWorkerFields{Ordinal: cut, ActivePromptID: &active, QueuedPrompts: &queue}
			want := "held-prompt"
			switch name {
			case "renamed":
				want = core.MirrorReplayCommandID(want)
			case "legacy":
				fields.QueuedPrompts = nil
			case "after-capture", "captured-empty":
				if name == "captured-empty" {
					fields.Steering = &core.SyncSteeringState{}
				}
				fields.Ordinal-- // The prompt was already queued, but the steer was not.
				want = ""
			case "missing":
				queue = queue[1:]
				want = ""
			}
			for range 2 {
				result, err := prepareMirrorCanonicalWithFields(id, fields, false)
				requireNoError(t, err)
				requireNoError(t, result.Canonical.Validate())
				for _, policy := range []checkpoint.QueueRestorePolicy{checkpoint.QueueRestorePolicyRestore, checkpoint.QueueRestorePolicyDefer} {
					seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, policy)
					requireNoError(t, err)
					requireNoError(t, seed.Validate())
					hold := seed.UncertainSteering
					if want == "" {
						if hold != nil {
							t.Fatalf("%s: unexpected hold %+v", policy, hold)
						}
						continue
					}
					if hold == nil || hold.CommandID != "steer" || hold.ActivePromptID != active || hold.QueuedPromptID != want {
						t.Errorf("%s: hold = %+v, want steer holding %q", policy, hold, want)
					}
					if policy == checkpoint.QueueRestorePolicyDefer && (len(seed.QueuedPrompts) != 1 || seed.QueuedPrompts[0].CommandID != want) {
						t.Errorf("deferred queue = %+v, want only %q", seed.QueuedPrompts, want)
					}
				}
			}
		})
	}
}
