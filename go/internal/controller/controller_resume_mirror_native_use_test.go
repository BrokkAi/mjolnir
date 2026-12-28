package controller

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// mirrorNativeUseProjectUnreadable projects the tombstone of an event the
// worker could not read, as the session manager does.
func mirrorNativeUseProjectUnreadable(t *testing.T, id string) {
	t.Helper()
	loaded, generation, err := store.LoadMaterializedSessionWithGeneration(id)
	requireNoError(t, err)
	ordinal := loaded.AppliedEventOrdinal + 1
	nowMs := int64(100)
	mutation := core.MaterializedSessionMutation{
		LastActivityAtMs: &nowMs,
		Transcript: []core.TranscriptMutation{core.TranscriptMutationUpsert{Item: core.TranscriptItem{
			StableID: fmt.Sprintf("system:unreadable-history-skipped:%d", ordinal), Position: ordinal,
			CreatedAtMs: nowMs, LastChangedAtMs: nowMs, Body: core.TranscriptBodySystem{Text: "skipped"},
		}}},
	}
	_, err = store.ApplyProjectionPage(id, generation, func(page *store.ProjectionPage) (struct{}, error) {
		outcome, err := page.ApplyUnreadable(ordinal, "", store.EventDigest(ordinal), &mutation)
		if err == nil && outcome != core.ProjectionApplyOutcomeApplied {
			err = fmt.Errorf("unreadable event %d: %v", ordinal, outcome)
		}
		return struct{}{}, err
	})
	requireNoError(t, err)
}

// mirrorNativeUseProjectPage projects observations as one relay page, as the
// session manager does when the worker delivers them together.
func mirrorNativeUseProjectPage(t *testing.T, id string, observations []core.RelayObservation) {
	t.Helper()
	loaded, generation, err := store.LoadMaterializedSessionWithGeneration(id)
	requireNoError(t, err)
	projection := *loaded
	index := transcript.NewProjectionIndex(&projection)
	type prepared struct {
		event    core.RelayEvent
		mutation core.MaterializedSessionMutation
	}
	var page []prepared
	for _, observation := range observations {
		event := core.RelayEvent{
			Format: core.RelayEventFormatV1, Ordinal: projection.AppliedEventOrdinal + 1,
			PreviousDigest: projection.AppliedEventDigest, RecordedAtMs: 100, Observation: observation,
		}
		event.Digest, err = core.RelayEventDigest(&event)
		requireNoError(t, err)
		projected, err := transcript.ProjectRelayEventIndexed(&projection, index, &event)
		requireNoError(t, err)
		page = append(page, prepared{event, projected.Mutation})
		requireNoError(t, transcript.ApplyCommittedProjectionEventIndexed(&projection, index, &event, projected.Mutation))
	}
	_, err = store.ApplyProjectionPage(id, generation, func(committed *store.ProjectionPage) (struct{}, error) {
		for _, next := range page {
			mutation := next.mutation
			outcome, err := committed.Apply(next.event.Ordinal, next.event.PreviousDigest, next.event.Digest, &mutation)
			if err == nil && outcome != core.ProjectionApplyOutcomeApplied {
				err = fmt.Errorf("event %d: %v", next.event.Ordinal, outcome)
			}
			if err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	requireNoError(t, err)
}

// A mirror restore keeps a native session it captured as unused only while
// nothing after the capture could have reached the harness. A user shell
// command runs outside the harness, whether it finished or was cancelled
// after the capture or the restore itself settles it. A prompt, a steer, a /clear or an event the
// projection could not read may have reached it, and so may a prompt the
// worker had started at the capture: a live worker claims it and sends it to
// the harness without journaling anything. A checkpoint-only worker captures
// an unclaimed prompt as the head of its queue instead. A retry, which finds
// the restore's settlement page already committed, decides the same.
func TestMirrorRestoreNativeUseFollowsWhatCouldReachTheHarness(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_NATIVE_USE_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	queueShell := core.RelayObservationCommandQueued{CommandID: "shell", Command: core.RelayCommandRunUserShell{Command: "ls"}, CreatedAtMs: 100}
	startShell := core.RelayObservationCommandStarted{CommandID: "shell", StartedAtMs: 101}
	shellOutput := core.RelayObservationUserShellOutput{CommandID: "shell", Command: "ls", Stdout: "a\n"}
	finishShell := core.RelayObservationCommandCompleted{CommandID: "shell", Outcome: core.RelayCommandOutcomeUserShell{Result: core.UserShellResult{
		Command: "ls", Status: core.UserShellStatusExited, Stdout: "a\n", DurationMs: 3,
	}}}
	queueCancel := core.RelayObservationCommandQueued{CommandID: "cancel", Command: core.RelayCommandCancelUserShell{ShellCommandID: "shell"}, CreatedAtMs: 100}
	cancelShell := []core.RelayObservation{
		core.RelayObservationCommandStarted{CommandID: "cancel", StartedAtMs: 102},
		core.RelayObservationCommandCompleted{CommandID: "cancel", Outcome: core.RelayCommandOutcomeUserShellCancelled{}},
		core.RelayObservationCommandCompleted{CommandID: "shell", Outcome: core.RelayCommandOutcomeUserShell{Result: core.UserShellResult{
			Command: "ls", Status: core.UserShellStatusCancelled, DurationMs: 3,
		}}},
	}
	queuePrompt := core.RelayObservationCommandQueued{CommandID: "prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100}
	startPrompt := core.RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 101}
	for _, tc := range []struct {
		name string
		// atCut is projected at or before the capture, after the harness
		// session opened; afterCut after it, one event a page, then
		// afterCutPage as one page.
		atCut, afterCut, afterCutPage []core.RelayObservation
		unreadable                    bool
		// active is the prompt the worker had started at the capture;
		// requeued is a prompt it captured at the head of its queue.
		active, requeued string
		wantUnknown      bool
	}{
		{name: "finished-shell-after-the-cut", afterCut: []core.RelayObservation{queueShell, startShell, shellOutput, finishShell}},
		{name: "open-shell-at-the-cut", atCut: []core.RelayObservation{queueShell, startShell}},
		{name: "open-shell-after-the-cut", afterCut: []core.RelayObservation{queueShell, startShell, shellOutput}},
		{name: "shell-cancelled-after-the-cut-in-one-page", atCut: []core.RelayObservation{queueShell, startShell},
			afterCutPage: append([]core.RelayObservation{queueCancel}, cancelShell...)},
		{name: "shell-cancelled-after-the-cut-across-pages", atCut: []core.RelayObservation{queueShell, startShell},
			afterCut: []core.RelayObservation{queueCancel}, afterCutPage: cancelShell},
		{name: "prompt-after-the-cut", afterCut: []core.RelayObservation{queuePrompt}, wantUnknown: true},
		{name: "started-prompt-after-the-cut", afterCut: []core.RelayObservation{queuePrompt, startPrompt}, wantUnknown: true},
		{name: "steer-at-the-cut", atCut: []core.RelayObservation{
			queuePrompt, startPrompt,
			core.RelayObservationCommandQueued{CommandID: "next", Command: core.RelayCommandPrompt{Prompt: textPrompt("next")}, CreatedAtMs: 100},
			core.RelayObservationCommandQueued{CommandID: "steer", Command: core.RelayCommandSteer{ActivePromptID: "prompt", QueuedPromptID: "next"}, CreatedAtMs: 100},
		}, wantUnknown: true},
		{name: "clear-after-the-cut", afterCut: []core.RelayObservation{
			core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearContext{}, CreatedAtMs: 100},
		}, wantUnknown: true},
		{name: "prompt-started-at-the-cut", atCut: []core.RelayObservation{queuePrompt, startPrompt}, active: "prompt", wantUnknown: true},
		{name: "prompt-requeued-at-the-cut", atCut: []core.RelayObservation{queuePrompt, startPrompt}, requeued: "prompt"},
		{name: "shell-then-unreadable-after-the-cut", afterCut: []core.RelayObservation{queueShell, startShell}, unreadable: true, wantUnknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "native-use-" + tc.name
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			projection := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&projection))
			opened := mirrorCanonicalProject(t, id, core.RelayObservationSessionOpened{NativeSessionID: "native"})
			cut := opened
			for _, observation := range tc.atCut {
				cut = mirrorCanonicalProject(t, id, observation)
			}
			for _, observation := range tc.afterCut {
				mirrorCanonicalProject(t, id, observation)
			}
			if len(tc.afterCutPage) != 0 {
				mirrorNativeUseProjectPage(t, id, tc.afterCutPage)
			}
			if tc.unreadable {
				mirrorNativeUseProjectUnreadable(t, id)
			}
			fields := core.SyncWorkerFields{
				Ordinal:           cut,
				NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "native", OpenedOrdinal: &opened, Usage: core.NativeSessionUseUnused},
			}
			if tc.active != "" || tc.requeued != "" {
				queue := []core.CanonicalQueuedPrompt{}
				if tc.requeued != "" {
					queue = append(queue, core.CanonicalQueuedPrompt{
						CommandID: tc.requeued, Kind: core.QueueKind(queuePrompt.Command),
						Content: []json.RawMessage{json.RawMessage(`{"text":"work","type":"text"}`)}, QueuedAtMs: 100,
					})
				}
				fields.QueuedPrompts = &queue
			}
			if tc.active != "" {
				active := tc.active
				fields.ActivePromptID = &active
			}
			want := core.NativeSessionUseUnused
			if tc.wantUnknown {
				want = core.NativeSessionUseUnknown
			}

			result, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			if result.EvidenceDowngraded != tc.wantUnknown || result.Canonical.NativeUseEvidence == nil ||
				result.Canonical.NativeUseEvidence.Usage != want {
				t.Fatalf("native evidence = %+v (downgraded %v), want %s", result.Canonical.NativeUseEvidence, result.EvidenceDowngraded, want)
			}
			saved, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)

			retry, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			after, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)
			if after.AppliedEventOrdinal != saved.AppliedEventOrdinal || after.AppliedEventDigest != saved.AppliedEventDigest ||
				retry.Canonical.EventFrontier != result.Canonical.EventFrontier ||
				retry.EvidenceDowngraded != result.EvidenceDowngraded ||
				!reflect.DeepEqual(retry.Canonical.NativeUseEvidence, result.Canonical.NativeUseEvidence) {
				t.Fatalf("the retry decided differently: frontier %d -> %d, evidence %+v (downgraded %v) -> %+v (downgraded %v)",
					saved.AppliedEventOrdinal, after.AppliedEventOrdinal,
					result.Canonical.NativeUseEvidence, result.EvidenceDowngraded, retry.Canonical.NativeUseEvidence, retry.EvidenceDowngraded)
			}
		})
	}
}
