package store

import (
	"path/filepath"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// steeringTestEvent projects the next relay event against current, as the
// live projector does, and advances current past it.
func steeringTestEvent(t *testing.T, current *core.MaterializedSession, observation core.RelayObservation) (core.RelayEvent, core.MaterializedSessionMutation) {
	t.Helper()
	event := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        current.AppliedEventOrdinal + 1,
		PreviousDigest: current.AppliedEventDigest,
		RecordedAtMs:   100,
		Observation:    observation,
	}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		t.Fatal(err)
	}
	event.Digest = digest
	projected, err := transcript.ProjectRelayEvent(current, &event)
	if err != nil {
		t.Fatal(err)
	}
	if err := transcript.ApplyCommittedProjectionEvent(current, &event, projected.Mutation); err != nil {
		t.Fatal(err)
	}
	return event, projected.Mutation
}

func steeringTestQueuePrompt(commandID string) core.RelayObservation {
	return core.RelayObservationCommandQueued{CommandID: commandID, Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{}}, CreatedAtMs: 1}
}

func steeringTestQueueSteer(commandID, queuedPromptID string) core.RelayObservation {
	return core.RelayObservationCommandQueued{CommandID: commandID, Command: core.RelayCommandSteer{ActivePromptID: "active", QueuedPromptID: queuedPromptID}, CreatedAtMs: 1}
}

func steeringTestState(t *testing.T, path string) (uint64, *core.SteeringOperation) {
	t.Helper()
	projected, err := loadSessionSteeringFrom(path, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if projected == nil {
		return 0, nil
	}
	return projected.ThroughOrdinal, projected.Steering
}

// Applying a relay event always folds its steering transition: the steering
// state follows the frontier through single events, replays and multi-event
// pages, and only the skip of an unreadable event leaves it unknown until a
// later transition states it again.
func TestApplyingRelayEventsKeepsTheSteeringStateAtTheFrontier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	record := session("session-1", "project-1")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	current, err := LoadMaterializedSessionFrom(path, "session-1")
	if err != nil || current == nil {
		t.Fatalf("load projection: %v, %v", current, err)
	}
	expect := func(stage string, through uint64, commandID string, status core.SteeringStatus) {
		t.Helper()
		gotThrough, steering := steeringTestState(t, path)
		if gotThrough != through {
			t.Fatalf("%s: steering state through %d, want %d", stage, gotThrough, through)
		}
		if commandID == "" {
			return
		}
		if steering == nil || steering.CommandID != commandID || steering.Status != status {
			t.Fatalf("%s: steering = %+v, want %s %s", stage, steering, commandID, status)
		}
	}

	// A page with no steering lifecycle does not claim to know the state.
	first, firstMutation := steeringTestEvent(t, current, steeringTestQueuePrompt("prompt-1"))
	if _, err := applyProjectionEventTest(path, "session-1", first.Ordinal, first.PreviousDigest, first.Digest, &firstMutation); err != nil {
		t.Fatal(err)
	}
	expect("ordinary event", 0, "", "")

	// A single steer event applied as a page of one records its state.
	steer, steerMutation := steeringTestEvent(t, current, steeringTestQueueSteer("steer-1", "prompt-1"))
	if _, err := applyProjectionEventTest(path, "session-1", steer.Ordinal, steer.PreviousDigest, steer.Digest, &steerMutation); err != nil {
		t.Fatal(err)
	}
	expect("steer event", steer.Ordinal, "steer-1", core.SteeringStatusPending)

	// A replay is not applied and leaves the state where it was.
	outcome, err := applyProjectionEventTest(path, "session-1", steer.Ordinal, steer.PreviousDigest, steer.Digest, &steerMutation)
	if err != nil || outcome != core.ProjectionApplyOutcomeAlreadyApplied {
		t.Fatalf("replay = %v, %v", outcome, err)
	}
	expect("replay", steer.Ordinal, "steer-1", core.SteeringStatusPending)

	// A page of several events folds each event's transition in order.
	ordinary, ordinaryMutation := steeringTestEvent(t, current, steeringTestQueuePrompt("prompt-2"))
	steered := core.RelayCommandKindSteer
	applied, appliedMutation := steeringTestEvent(t, current, core.RelayObservationCommandCompleted{
		Command: &steered, CommandID: "steer-1", Outcome: core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-1"},
	})
	if _, err := applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
		for _, next := range []struct {
			event    core.RelayEvent
			mutation core.MaterializedSessionMutation
		}{{ordinary, ordinaryMutation}, {applied, appliedMutation}} {
			if outcome, err := page.Apply(next.event.Ordinal, next.event.PreviousDigest, next.event.Digest, &next.mutation); err != nil || outcome != core.ProjectionApplyOutcomeApplied {
				t.Fatalf("apply %d = %v, %v", next.event.Ordinal, outcome, err)
			}
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	expect("multi-event page", applied.Ordinal, "steer-1", core.SteeringStatusApplied)

	// The skip of an unreadable event after a real one in the same page loses
	// that event's transition: the state stays at the frontier before the
	// page, and an ordinary page after it does not claim it either.
	beforeSkip, beforeSkipMutation := steeringTestEvent(t, current, steeringTestQueuePrompt("prompt-3"))
	skippedOrdinal, skippedDigest := current.AppliedEventOrdinal+1, strings.Repeat("6", 64)
	skippedMutation := core.MaterializedSessionMutation{}
	if err := transcript.ApplyCommittedSkippedProjectionEvent(current, skippedOrdinal, skippedDigest, skippedMutation); err != nil {
		t.Fatal(err)
	}
	if _, err := applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
		if outcome, err := page.Apply(beforeSkip.Ordinal, beforeSkip.PreviousDigest, beforeSkip.Digest, &beforeSkipMutation); err != nil || outcome != core.ProjectionApplyOutcomeApplied {
			t.Fatalf("apply %d = %v, %v", beforeSkip.Ordinal, outcome, err)
		}
		if outcome, err := page.ApplyUnreadable(skippedOrdinal, beforeSkip.Digest, skippedDigest, &skippedMutation); err != nil || outcome != core.ProjectionApplyOutcomeApplied {
			t.Fatalf("skip %d = %v, %v", skippedOrdinal, outcome, err)
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	expect("unreadable skip", applied.Ordinal, "steer-1", core.SteeringStatusApplied)
	afterSkip, afterSkipMutation := steeringTestEvent(t, current, steeringTestQueuePrompt("prompt-4"))
	if _, err := applyProjectionEventTest(path, "session-1", afterSkip.Ordinal, afterSkip.PreviousDigest, afterSkip.Digest, &afterSkipMutation); err != nil {
		t.Fatal(err)
	}
	expect("ordinary event after a skip", applied.Ordinal, "steer-1", core.SteeringStatusApplied)

	// A later steer states the state again.
	restated, restatedMutation := steeringTestEvent(t, current, steeringTestQueueSteer("steer-2", "prompt-4"))
	if _, err := applyProjectionEventTest(path, "session-1", restated.Ordinal, restated.PreviousDigest, restated.Digest, &restatedMutation); err != nil {
		t.Fatal(err)
	}
	expect("steer after a skip", restated.Ordinal, "steer-2", core.SteeringStatusPending)
}
