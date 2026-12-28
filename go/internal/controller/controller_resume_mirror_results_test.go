package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// The projection a mirror restore installs is rebuilt from the canonical
// snapshot, which holds neither result. A caller waiting on a /clear that the
// restore settled reads LastCommandResult, so the install and the rollback of
// a failed resume both put it back beside LastTurnOutcome.
func TestMirrorRestoreInstallAndRollbackKeepTheSettledClearResult(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_RESULTS_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const id = "mirror-results"
	state := core.NewStateState()
	state.Sessions.Insert(id, store.CheckpointTestSession(id))
	requireNoError(t, store.SaveState(&state))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 101})
	clearAccepted := mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearContext{}, CreatedAtMs: 102})
	cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "clear", StartedAtMs: 103})
	queue := []core.CanonicalQueuedPrompt{}
	active := "prompt"
	fields := core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &queue, ActivePromptID: &active}

	result, err := prepareMirrorCanonicalWithFields(id, fields, false)
	requireNoError(t, err)
	requireNoError(t, result.Canonical.Validate())
	wantResult := func(where string, loaded *core.MaterializedSession) {
		t.Helper()
		if loaded.LastCommandResult == nil || loaded.LastCommandResult.CommandID != "clear" ||
			loaded.LastCommandResult.AcceptedOrdinal == nil || *loaded.LastCommandResult.AcceptedOrdinal != clearAccepted {
			t.Fatalf("%s: last command result = %+v, want the /clear accepted at %d", where, loaded.LastCommandResult, clearAccepted)
		}
		if loaded.LastTurnOutcome == nil || loaded.LastTurnOutcome.CommandID != "prompt" {
			t.Fatalf("%s: last turn outcome = %+v, want the interrupted prompt", where, loaded.LastTurnOutcome)
		}
	}

	// The install, as the resume does it: rebuild from the archive's canonical
	// snapshot and put the mirror's results back.
	canonical := result.Canonical
	build := core.SpawnBlocking(func() async.Result[core.MaterializedSession] {
		materialized, err := transcript.MaterializedSessionFromCanonical(id, &canonical)
		if err == nil {
			result.Results.applyTo(&materialized)
		}
		return async.Result[core.MaterializedSession]{Value: materialized, Err: err}
	})
	requireNoError(t, restoreArchiveProjection(context.Background(), id, &canonical, build, checkpoint.QueueRestorePolicyRestore, false, nil, result.Results))
	installed, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	wantResult("after the install", installed)

	// A failed resume whose worker moved the frontier rebuilds from the archive.
	mirrorCanonicalProject(t, id, core.RelayObservationNotice{Message: "from the failed worker"})
	restoreProjectionAfterFailedResumeWithResults(id, &canonical, false, result.Results)
	rolledBack, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if rolledBack.AppliedEventOrdinal != canonical.EventFrontier {
		t.Fatalf("rolled back to %d, want the archive's %d", rolledBack.AppliedEventOrdinal, canonical.EventFrontier)
	}
	wantResult("after the rollback", rolledBack)
}

// The stored frontier can move after the restore planned its install, as a
// retained worker's events do. The install then rebuilds the projection from
// the canonical snapshot, which holds neither result, and it must still put
// both back.
func TestMirrorRestoreFallbackRebuildKeepsTheSettledResults(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_FALLBACK_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const id = "mirror-fallback"
	state := core.NewStateState()
	state.Sessions.Insert(id, store.CheckpointTestSession(id))
	requireNoError(t, store.SaveState(&state))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 101})
	clearAccepted := mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearContext{}, CreatedAtMs: 102})
	cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "clear", StartedAtMs: 103})
	queue := []core.CanonicalQueuedPrompt{}
	active := "prompt"
	result, err := prepareMirrorCanonicalWithFields(id, core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &queue, ActivePromptID: &active}, false)
	requireNoError(t, err)
	canonical := result.Canonical

	mirrorCanonicalProject(t, id, core.RelayObservationNotice{Message: "from the retained worker"})
	requireNoError(t, restoreArchiveProjectionBody(context.Background(), id, &canonical, nil, checkpoint.QueueRestorePolicyRestore, false, nil, result.Results))
	installed, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if installed.AppliedEventOrdinal != canonical.EventFrontier {
		t.Fatalf("installed at %d, want the archive's %d", installed.AppliedEventOrdinal, canonical.EventFrontier)
	}
	if installed.LastCommandResult == nil || installed.LastCommandResult.AcceptedOrdinal == nil || *installed.LastCommandResult.AcceptedOrdinal != clearAccepted ||
		installed.LastTurnOutcome == nil || installed.LastTurnOutcome.CommandID != "prompt" {
		t.Fatalf("results after the fallback rebuild: command %+v, turn %+v", installed.LastCommandResult, installed.LastTurnOutcome)
	}
}

// A rebuilt projection loses session_steering unless the restore writes the
// canonical hold alongside the queue. A matching frontier can also lack a row.
func TestMirrorRestoreInstallAndRollbackRestoreSteering(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_INSTALL_STEERING_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const id = "mirror-steering"
	state := core.NewStateState()
	state.Sessions.Insert(id, store.CheckpointTestSession(id))
	requireNoError(t, store.SaveState(&state))
	canonical := resumeOriginClaudePriorSnapshot()
	canonical.QueuedPrompts = []core.CanonicalQueuedPrompt{{
		CommandID: "held", Content: []json.RawMessage{json.RawMessage(`{"text":"work","type":"text"}`)}, QueuedAtMs: 100,
	}}
	canonical.UncertainSteering = &core.CanonicalUncertainSteering{
		CommandID: "steer", ActivePromptID: "first", QueuedPromptID: "held", Message: ctlStr("delivery unknown"),
	}
	projection, err := transcript.MaterializedSessionFromCanonical(id, &canonical)
	requireNoError(t, err)
	want := &store.ProjectedSteering{
		ThroughOrdinal: canonical.EventFrontier, ThroughDigest: canonical.EventFrontierDigest,
		Steering: &core.SteeringOperation{
			CommandID: "steer", ActivePromptID: "first", QueuedPromptID: "held",
			Status: core.SteeringStatusUnconfirmed, Message: ctlStr("delivery unknown"),
		},
	}
	canonical.QueuedPrompts = append(canonical.QueuedPrompts, core.CanonicalQueuedPrompt{
		CommandID: "ordinary", Content: []json.RawMessage{json.RawMessage(`{"text":"later","type":"text"}`)}, QueuedAtMs: 101,
	})
	// A failed worker or a replay rename can leave a different queue at the same frontier.
	projection.QueuedPrompts[0].CommandID = "before-rename"
	for _, tc := range []struct {
		name   string
		policy checkpoint.QueueRestorePolicy
		ids    []string
	}{
		{"install", checkpoint.QueueRestorePolicyRestore, []string{"held", "ordinary"}},
		{"rollback", checkpoint.QueueRestorePolicyRestore, []string{"held", "ordinary"}},
		{"defer", checkpoint.QueueRestorePolicyDefer, []string{"held"}},
		{"discard", checkpoint.QueueRestorePolicyDiscard, nil},
		{"discard_deferring_mail", checkpoint.QueueRestorePolicyDiscardDeferringMail, nil},
	} {
		for _, frontier := range []string{"matching", "advanced"} {
			t.Run(tc.name+"/"+frontier, func(t *testing.T) {
				requireNoError(t, store.SaveMaterializedSession(&projection))
				if frontier == "advanced" {
					mirrorCanonicalProject(t, id, core.RelayObservationNotice{Message: "later event"})
				}
				if tc.name == "rollback" {
					restoreProjectionAfterFailedResume(id, &canonical, false)
				} else {
					requireNoError(t, restoreArchiveProjection(context.Background(), id, &canonical, nil, tc.policy, false, nil, mirrorProjectedResults{}))
				}
				got, err := store.LoadSessionSteering(id)
				requireNoError(t, err)
				expected := *want
				if len(tc.ids) == 0 {
					expected.Steering = nil
				}
				if !reflect.DeepEqual(got, &expected) {
					t.Fatalf("projected steering = %+v, want %+v", got, expected)
				}
				loaded, err := store.LoadMaterializedSession(id)
				requireNoError(t, err)
				var ids []string
				for _, q := range loaded.QueuedPrompts {
					ids = append(ids, q.CommandID)
				}
				if !reflect.DeepEqual(ids, tc.ids) {
					t.Fatalf("queue = %v, want %v", ids, tc.ids)
				}
			})
		}
	}
}
