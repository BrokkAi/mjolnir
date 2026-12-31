// Port of the `#[cfg(test)]` items of
// mj-controller/src/controller/resume/mirror_canonical.rs.

package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// The caller holds the session sync slot and lifecycle admission throughout restore.
func prepareMirrorCanonical(sessionID string, sessionDir string, manifest *checkpoint.Manifest) (MirrorCanonical, error) {
	fields, err := readMirrorWorkerFields(context.Background(), sessionDir, manifest)
	if err != nil {
		return MirrorCanonical{}, err
	}
	return prepareMirrorCanonicalWithFields(sessionID, fields, false)
}

func mirrorCanonicalApply(t *testing.T, projection *core.MaterializedSession, observation core.RelayObservation) {
	t.Helper()
	event := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        projection.AppliedEventOrdinal + 1,
		PreviousDigest: projection.AppliedEventDigest,
		Digest:         "",
		RecordedAtMs:   100,
		CommandID:      nil,
		Observation:    observation,
	}
	digest, err := core.RelayEventDigest(&event)
	requireNoError(t, err)
	event.Digest = digest
	projected, err := transcript.ProjectRelayEvent(projection, &event)
	requireNoError(t, err)
	requireNoError(t, transcript.ApplyCommittedProjectionEvent(projection, &event, projected.Mutation))
}

// mirrorCanonicalProject projects one event into the stored projection, as
// live projection does, so SQLite records its command acceptance, settlement,
// configuration result and steering state. It returns the event's ordinal.
func mirrorCanonicalProject(t *testing.T, id string, observation core.RelayObservation) uint64 {
	t.Helper()
	loaded, generation, err := store.LoadMaterializedSessionWithGeneration(id)
	requireNoError(t, err)
	event := core.RelayEvent{
		Format: core.RelayEventFormatV1, Ordinal: loaded.AppliedEventOrdinal + 1,
		PreviousDigest: loaded.AppliedEventDigest, RecordedAtMs: 100, Observation: observation,
	}
	digest, err := core.RelayEventDigest(&event)
	requireNoError(t, err)
	event.Digest = digest
	projected, err := transcript.ProjectRelayEvent(loaded, &event)
	requireNoError(t, err)
	outcome, err := store.ApplyProjectionEvent(id, generation, event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation)
	requireNoError(t, err)
	if outcome != core.ProjectionApplyOutcomeApplied {
		t.Fatalf("%s: apply event %d = %v", id, event.Ordinal, outcome)
	}
	return event.Ordinal
}

func mirrorCanonicalText(text string) acpschema.ContentBlock {
	return acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
}

// Hard-won: #1594: a queued mailbox wake without inline content could not be restored.
func TestMirrorCanonicalRestoreSettlementAndFields(t *testing.T) {
	const child = "MJ_MIRROR_CANONICAL_TEST_CHILD"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	for _, tc := range []struct {
		id    string
		kind  int
		stale bool
	}{
		{"user", 0, true},
		{"autonomous", 1, false},
		{"idle", 2, false},
		{"wake", 3, true},
		{"wake-with-prompt", 4, false},
	} {
		id, kind, stale := tc.id, tc.kind, tc.stale
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		if kind >= 3 {
			requireNoError(t, store.SaveMaterializedSession(&projection))
			message := core.MailboxEvent{
				Key:         "late",
				Source:      "source",
				Wake:        true,
				CreatedAtMs: 1,
				Body:        core.MailboxEventBodyOperatorAway{Request: "away"},
			}
			event := core.RelayEvent{
				Format:         core.RelayEventFormatV1,
				Ordinal:        1,
				PreviousDigest: projection.AppliedEventDigest,
				Digest:         "",
				RecordedAtMs:   100,
				CommandID:      nil,
				Observation: core.RelayObservationCommandQueued{
					CommandID:     "mailbox-wake-late",
					Command:       core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message}},
					CreatedAtMs:   100,
					InsertAtFront: false,
				},
			}
			digest, err := core.RelayEventDigest(&event)
			requireNoError(t, err)
			event.Digest = digest
			projected, err := transcript.ProjectRelayEvent(&projection, &event)
			requireNoError(t, err)
			generation, err := store.ReadProjectionGeneration(id)
			requireNoError(t, err)
			_, err = store.ApplyProjectionEvent(id, generation, event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation)
			requireNoError(t, err)
			requireNoError(t, transcript.ApplyCommittedProjectionEvent(&projection, &event, projected.Mutation))
		}
		if kind == 0 {
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
				CommandID:     "prompt",
				Command:       core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
				CreatedAtMs:   100,
				InsertAtFront: false,
			})
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 100})
		} else if kind == 1 {
			mirrorCanonicalApply(t, &projection, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100})
		}
		if kind < 2 {
			mirrorCanonicalApply(t, &projection, core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
				Kind:     acpschema.SessionUpdateKindToolCall,
				ToolCall: &acpschema.ToolCall{ToolCallID: "tool", Title: "work"},
			}})
			mirrorCanonicalApply(t, &projection, core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
				Kind:              acpschema.SessionUpdateKindAgentMessageChunk,
				AgentMessageChunk: &acpschema.ContentChunk{Content: mirrorCanonicalText("unfinished")},
			}})
		}
		requireNoError(t, store.SaveMaterializedSession(&projection))
		mailbox := core.CanonicalMailbox{
			ScheduledWakes:     []core.ScheduledWake{{ID: "daily", Cron: "0 9 * * *", Prompt: "check", NextFireAtMs: 1234, Recurring: true}},
			DeliveredEventKeys: map[string]uint64{"delivered": 1},
		}
		mailbox.PendingEvents = append(mailbox.PendingEvents, core.MailboxEvent{
			Key:         "pending",
			Source:      "source",
			Wake:        false,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyOperatorAway{Request: "away"},
		})
		ordinal := projection.AppliedEventOrdinal
		if stale {
			ordinal--
		}
		wakePrompts := map[string][]json.RawMessage{}
		if kind == 4 {
			wakePrompts["mailbox-wake-late"] = []json.RawMessage{json.RawMessage(`{"type":"text","text":"wake prompt"}`)}
		}
		opened := uint64(0)
		fields := core.SyncWorkerFields{
			Ordinal:           ordinal,
			AssessmentState:   nil,
			NotificationStack: nil,
			Mailbox:           core.CheckpointMailboxRead{Mailbox: mailbox, WakePrompts: wakePrompts},
			NativeUseEvidence: &core.NativeSessionUseEvidence{
				Version:         1,
				NativeSessionID: "native",
				OpenedOrdinal:   &opened,
				Usage:           core.NativeSessionUseUnused,
			},
			PendingPromptContext: nil,
		}
		bytes, err := json.Marshal(fields)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(dir, "fields.json"), bytes, 0o666))
		manifest := checkpoint.Manifest{
			RepositoriesCovered: []string{},
			PrimaryRepository:   nil,
			Files: []checkpoint.ManifestFile{{
				Path:        "fields.json",
				SyncType:    core.SyncTypeWholeFile,
				Inode:       nil,
				Storage:     "fields.json",
				Len:         uint64(len(bytes)),
				Sha256:      nil,
				ChunkHashes: []string{},
				TailSha256:  nil,
				PageSize:    nil,
				PageHashes:  []string{},
				Patches:     []checkpoint.SqlitePatch{},
			}},
			WorkerFieldsOrdinal: ordinal,
			Trigger:             "test",
			Git:                 core.GitCaptureBorrowed{},
			GitOrdinal:          nil,
			GitOrdinals:         map[string]uint64{},
			RetainedCheckouts:   map[string]string{},
			GitCaptureTimes:     nil,
			HistoryOnly:         false,
			GitNotices:          []string{},
		}
		result, err := prepareMirrorCanonical(id, dir, &manifest)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		if !mirrorMailboxEqual(result.SeedMailbox, mailbox) {
			t.Fatalf("%s: seed mailbox = %+v, want %+v", id, result.SeedMailbox, mailbox)
		}
		wantDropped := []string{}
		if kind == 3 {
			wantDropped = []string{"late"}
		}
		if !slices.Equal(result.DroppedMailboxKeys, wantDropped) || result.DroppedMailboxKeys == nil {
			t.Fatalf("%s: dropped keys = %#v, want %#v", id, result.DroppedMailboxKeys, wantDropped)
		}
		if kind == 3 && len(result.Canonical.QueuedPrompts) != 0 {
			t.Fatalf("%s: queued prompts = %+v", id, result.Canonical.QueuedPrompts)
		}
		if kind == 4 {
			if len(result.Canonical.QueuedPrompts) != 1 {
				t.Fatalf("%s: queued prompts = %+v", id, result.Canonical.QueuedPrompts)
			}
			content := result.Canonical.QueuedPrompts[0].Content
			if len(content) != 1 || string(content[0]) != `{"type":"text","text":"wake prompt"}` {
				t.Fatalf("%s: queued prompt content = %s", id, content)
			}
		}
		if result.EvidenceDowngraded != stale {
			t.Fatalf("%s: evidence downgraded = %v, want %v", id, result.EvidenceDowngraded, stale)
		}
		wantUsage := core.NativeSessionUseUnused
		if stale {
			wantUsage = core.NativeSessionUseUnknown
		}
		if result.Canonical.NativeUseEvidence == nil || result.Canonical.NativeUseEvidence.Usage != wantUsage {
			t.Fatalf("%s: native use evidence = %+v, want usage %v", id, result.Canonical.NativeUseEvidence, wantUsage)
		}
		if result.SettledInterruptedTurn != (kind == 0) {
			t.Fatalf("%s: settled interrupted turn = %v", id, result.SettledInterruptedTurn)
		}
		saved, err := store.LoadMaterializedSession(id)
		requireNoError(t, err)
		if saved == nil {
			t.Fatalf("%s: the saved projection is missing", id)
		}
		wantOrdinal := projection.AppliedEventOrdinal
		if kind < 2 {
			wantOrdinal++
		}
		if saved.AppliedEventOrdinal != wantOrdinal {
			t.Fatalf("%s: applied ordinal = %d, want %d", id, saved.AppliedEventOrdinal, wantOrdinal)
		}
		if kind == 0 {
			interrupted := false
			for _, item := range saved.Transcript {
				if strings.HasPrefix(item.StableID, core.WorkInterruptedItemPrefix) {
					interrupted = true
				}
			}
			if !interrupted {
				t.Fatalf("%s: no work-interrupted item in the saved transcript", id)
			}
		}
		if kind < 2 {
			var tool *core.TranscriptItem
			for _, item := range saved.Transcript {
				if item.StableID == "tool:tool" {
					tool = item
					break
				}
			}
			if tool == nil {
				t.Fatalf("%s: no tool item in the saved transcript", id)
			}
			body, ok := tool.Body.(core.TranscriptBodyTool)
			if !ok {
				t.Fatal("missing tool")
			}
			if status, ok := body.Call.RawStatus(); !ok || status != "failed" {
				t.Fatalf("%s: tool status = %q, %v", id, status, ok)
			}
		}
		retry, err := prepareMirrorCanonical(id, dir, &manifest)
		requireNoError(t, err)
		requireNoError(t, retry.Canonical.Validate())
		if retry.Canonical.EventFrontier != saved.AppliedEventOrdinal {
			t.Fatalf("%s: retry frontier = %d, want %d", id, retry.Canonical.EventFrontier, saved.AppliedEventOrdinal)
		}
	}
}

// Hard-won: #2133: a live mirror captured mid-turn retains per-command mailbox
// contexts for the active turn (and prompts settled between S and F), plus
// worker-ahead notification/native-use ordinals when S > F.
func TestMirrorCanonicalReconcilesActiveTurnMailboxContextsAndFrontierBounds(t *testing.T) {
	const child = "MJ_MIRROR_CANONICAL_MAILBOX_TEST_CHILD"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)

	rawBlock := func(text string) json.RawMessage {
		data, err := core.SerdeJSON(mirrorCanonicalText(text))
		requireNoError(t, err)
		return data
	}

	// CommandStarted reaches the projection before the worker claims the prompt.
	for _, pending := range []bool{true, false} {
		id := "claimed-at-cut"
		if pending {
			id = "pending-at-cut"
		}
		state := core.NewStateState()
		state.Sessions.Insert(id, store.CheckpointTestSession(id))
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		prompt := "prompt-first"
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID: prompt, CreatedAtMs: 100,
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: prompt, StartedAtMs: 101})
		requireNoError(t, store.SaveMaterializedSession(&projection))
		queue := []core.CanonicalQueuedPrompt{}
		fields := core.SyncWorkerFields{Ordinal: projection.AppliedEventOrdinal, QueuedPrompts: &queue}
		if pending {
			queue = append(queue, core.CanonicalQueuedPrompt{
				CommandID: prompt, QueuedAtMs: 100,
				Kind:    core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content: []json.RawMessage{rawBlock("work")},
			})
			fields.Mailbox.Mailbox.QuotaInput.FrozenPromptContexts = map[string]string{prompt: "frozen"}
		} else {
			// Older workers also wrote this shape for unclaimed prompts.
			fields.ActivePromptID = &prompt
		}
		data, err := json.Marshal(fields)
		requireNoError(t, err)
		var decoded core.SyncWorkerFields
		requireNoError(t, json.Unmarshal(data, &decoded))
		result, err := prepareMirrorCanonicalWithFields(id, decoded, false)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		got := result.Canonical.QueuedPrompts
		// The pending prompt goes back to the queue unsettled.
		if result.SettledInterruptedTurn == pending || (!pending && len(got) != 0) {
			t.Fatalf("%s: settled=%v queue=%+v", id, result.SettledInterruptedTurn, got)
		}
		if pending && (len(got) != 1 || core.IsRestartContinuation(got[0].CommandID) || !reflect.DeepEqual(got[0].Content, queue[0].Content) || result.Canonical.Mailbox.QuotaInput.FrozenPromptContexts[got[0].CommandID] != "frozen") {
			t.Fatalf("%s: queue=%+v mailbox=%+v", id, got, result.Canonical.Mailbox)
		}
	}

	// The projection still queues a restart recovery the worker finished
	// cancelling before the capture. Restore follows the captured queue and
	// neither restores nor recreates the recovery, with or without Spot
	// replacement.
	for _, replacement := range []bool{false, true} {
		id := "cancelled-recovery"
		if replacement {
			id += "-replacement"
		}
		state := core.NewStateState()
		state.Sessions.Insert(id, store.CheckpointTestSession(id))
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		original, later := "original-turn", "later-prompt"
		recovery := core.RestartContinuationID(original)
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID: original, CreatedAtMs: 100,
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("first task")}},
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: original, StartedAtMs: 101})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID: later, CreatedAtMs: 102,
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("second task")}},
		})
		reason := core.OutcomeReasonWorkerRestarted
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandInterrupted{
			CommandID: original, Command: core.RelayCommandKindPrompt, Reason: &reason, ContinuationID: &recovery, Message: "restart",
		})
		if len(projection.QueuedPrompts) != 2 || projection.QueuedPrompts[0].CommandID != recovery {
			t.Fatalf("%s: projected queue %+v", id, projection.QueuedPrompts)
		}
		requireNoError(t, store.SaveMaterializedSession(&projection))
		frozen := "frozen handoff"
		queue := []core.CanonicalQueuedPrompt{{
			CommandID: later, QueuedAtMs: 102,
			Kind:    core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
			Content: []json.RawMessage{rawBlock("second task")},
		}}
		fields := core.SyncWorkerFields{Ordinal: projection.AppliedEventOrdinal + 2, QueuedPrompts: &queue, PendingPromptContext: &frozen}
		result, err := prepareMirrorCanonicalWithFields(id, fields, replacement)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		got := result.Canonical.QueuedPrompts
		pending := result.Canonical.PendingPromptContext
		if result.ContinuationID != "" || len(got) != 1 || got[0].CommandID != later ||
			pending == nil || strings.Count(*pending, frozen) != 1 {
			t.Fatalf("%s: continuation=%q queue=%+v pending=%v", id, result.ContinuationID, got, pending)
		}
	}

	// A configuration change the projection saw start but not settle is the
	// head of the captured queue. Restore keeps it, under its own ID and
	// ahead of the prompt, and settles no turn.
	{
		id := "config-at-cut"
		state := core.NewStateState()
		state.Sessions.Insert(id, store.CheckpointTestSession(id))
		requireNoError(t, store.SaveState(&state))
		projection := core.MaterializedSessionEmpty(id)
		config, later := "config-model", "prompt-after"
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID: config, CreatedAtMs: 100, Command: core.RelayCommandSetConfig{Key: "model", Value: "opus"},
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID: later, CreatedAtMs: 101,
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: config, StartedAtMs: 102})
		requireNoError(t, store.SaveMaterializedSession(&projection))
		content, err := transcript.QueuedCommandContent(config, core.RelayCommandSetConfig{Key: "model", Value: "opus"})
		requireNoError(t, err)
		queue := []core.CanonicalQueuedPrompt{{
			CommandID: config, QueuedAtMs: 103, Content: content,
			Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindSetConfig, Key: "model", Value: "opus"},
		}, {
			CommandID: later, QueuedAtMs: 101, Content: []json.RawMessage{rawBlock("work")},
			Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		}}
		fields := core.SyncWorkerFields{Ordinal: projection.AppliedEventOrdinal, QueuedPrompts: &queue}
		data, err := json.Marshal(fields)
		requireNoError(t, err)
		var decoded core.SyncWorkerFields
		requireNoError(t, json.Unmarshal(data, &decoded))
		result, err := prepareMirrorCanonicalWithFields(id, decoded, false)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		if result.SettledInterruptedTurn || result.ContinuationID != "" || !reflect.DeepEqual(result.Canonical.QueuedPrompts, queue) {
			t.Fatalf("%s: settled=%v continuation=%q queue=%+v", id, result.SettledInterruptedTurn, result.ContinuationID, result.Canonical.QueuedPrompts)
		}
	}

	// Restore seeds the configuration from the projection, which can be newer
	// than the cut. A captured configuration change that settled after the
	// cut is part of that configuration and is not sent again; one that has
	// not settled is. The store keeps each settled change's own result.
	{
		project := func(id string, observation core.RelayObservation) uint64 {
			t.Helper()
			return mirrorCanonicalProject(t, id, observation)
		}
		setConfig := func(key, value string) core.RelayCommandSetConfig {
			return core.RelayCommandSetConfig{Key: key, Value: value}
		}
		queuedConfig := func(id string, command core.RelayCommand) core.CanonicalQueuedPrompt {
			content, err := transcript.QueuedCommandContent(id, command)
			requireNoError(t, err)
			return core.CanonicalQueuedPrompt{
				CommandID: id, QueuedAtMs: 100, Content: content,
				Kind: core.QueueKind(command),
			}
		}
		queuedPrompt := core.CanonicalQueuedPrompt{
			CommandID: "prompt", QueuedAtMs: 100, Content: []json.RawMessage{rawBlock("work")},
			Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		}
		promptCommand := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}}
		newSession := func(id string) {
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			empty := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&empty))
		}
		restore := func(id string, cut uint64, queue []core.CanonicalQueuedPrompt) MirrorCanonical {
			t.Helper()
			fields := core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &queue}
			result, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			mirrorCut := struct {
				V0 core.CanonicalMailbox
				V1 uint64
			}{V0: result.SeedMailbox, V1: cut}
			requireNoError(t, restoreArchiveProjectionBody(context.Background(), id, &result.Canonical, nil, checkpoint.QueueRestorePolicyRestore, false, &mirrorCut, mirrorProjectedResults{}))
			return result
		}
		queueIDs := func(queue []core.CanonicalQueuedPrompt) []string {
			ids := make([]string, 0, len(queue))
			for _, queued := range queue {
				ids = append(ids, queued.CommandID)
			}
			return ids
		}
		requireConfigResult := func(id, commandID string, wantDone, wantRejected bool) {
			t.Helper()
			rejection, done, err := store.LoadConfigResult(id, commandID)
			requireNoError(t, err)
			if done != wantDone || (rejection != nil) != wantRejected {
				t.Fatalf("%s: result of %s: done=%v rejection=%v, want done=%v rejected=%v", id, commandID, done, rejection, wantDone, wantRejected)
			}
		}

		{
			id := "mode-settled-after-cut"
			newSession(id)
			mode := core.RelayCommandSetSessionMode{ModeID: "plan"}
			off := core.RelayCommandRestoreExecutionMode{}
			project(id, core.RelayObservationCommandQueued{CommandID: "mode-command", Command: mode, CreatedAtMs: 100})
			project(id, core.RelayObservationCommandQueued{CommandID: "restore-command", Command: off, CreatedAtMs: 100})
			cut := project(id, core.RelayObservationCommandStarted{CommandID: "mode-command", StartedAtMs: 101})
			project(id, core.RelayObservationCommandCompleted{CommandID: "mode-command", Outcome: core.RelayCommandOutcomeSessionModeSet{}})
			result := restore(id, cut, []core.CanonicalQueuedPrompt{queuedConfig("mode-command", mode), queuedConfig("restore-command", off)})
			if q := result.Canonical.QueuedPrompts; len(q) != 1 || q[0].CommandID != "restore-command" || q[0].Kind != core.QueueKind(off) {
				t.Fatalf("mode queue = %+v", q)
			}
		}
		// #2936: model=opus has started at the cut, then completes; the
		// queued prompt runs; the user sets model=sonnet, which completes;
		// the host is lost.
		{
			id := "config-superseded-after-cut"
			newSession(id)
			project(id, core.RelayObservationCommandQueued{CommandID: "opus", CreatedAtMs: 100, Command: setConfig("model", "opus")})
			project(id, core.RelayObservationCommandQueued{CommandID: "prompt", CreatedAtMs: 100, Command: promptCommand})
			cut := project(id, core.RelayObservationCommandStarted{CommandID: "opus", StartedAtMs: 101})
			project(id, core.RelayObservationCommandCompleted{CommandID: "opus", Outcome: core.RelayCommandOutcomeConfigured{}})
			project(id, core.RelayObservationConfigurationUpdated{Key: "model", Value: "opus"})
			project(id, core.RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 102})
			project(id, core.RelayObservationCommandCompleted{CommandID: "prompt", Outcome: core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)}})
			project(id, core.RelayObservationCommandQueued{CommandID: "sonnet", CreatedAtMs: 103, Command: setConfig("model", "sonnet")})
			project(id, core.RelayObservationCommandStarted{CommandID: "sonnet", StartedAtMs: 104})
			project(id, core.RelayObservationCommandCompleted{CommandID: "sonnet", Outcome: core.RelayCommandOutcomeConfigured{}})
			project(id, core.RelayObservationConfigurationUpdated{Key: "model", Value: "sonnet"})

			result := restore(id, cut, []core.CanonicalQueuedPrompt{queuedConfig("opus", setConfig("model", "opus")), queuedPrompt})
			// The prompt runs again, because restore returns the workspace to the cut.
			want := []string{core.MirrorReplayCommandID("prompt")}
			if got := queueIDs(result.Canonical.QueuedPrompts); !slices.Equal(got, want) {
				t.Fatalf("%s: queue = %v, want %v", id, got, want)
			}
			seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			if seed.AcceptedConfig["model"] != "sonnet" {
				t.Fatalf("%s: seeded config = %v, want model=sonnet", id, seed.AcceptedConfig)
			}
			requireConfigResult(id, "opus", true, false)
			requireConfigResult(id, "sonnet", true, false)
		}

		// model=opus has started at the cut and settles after it, applied or
		// rejected; effort=high, queued behind it, has started and not
		// settled when the host is lost.
		for _, rejected := range []bool{false, true} {
			id := "config-settled-after-cut"
			if rejected {
				id = "config-rejected-after-cut"
			}
			newSession(id)
			project(id, core.RelayObservationCommandQueued{CommandID: "opus", CreatedAtMs: 100, Command: setConfig("model", "opus")})
			project(id, core.RelayObservationCommandQueued{CommandID: "effort", CreatedAtMs: 100, Command: setConfig("effort", "high")})
			project(id, core.RelayObservationCommandQueued{CommandID: "prompt", CreatedAtMs: 100, Command: promptCommand})
			cut := project(id, core.RelayObservationCommandStarted{CommandID: "opus", StartedAtMs: 101})
			wantModel := "opus"
			if rejected {
				wantModel = ""
				project(id, core.RelayObservationCommandRejected{CommandID: "opus", Command: core.RelayCommandKindSetConfig, Message: "unknown model"})
			} else {
				project(id, core.RelayObservationCommandCompleted{CommandID: "opus", Outcome: core.RelayCommandOutcomeConfigured{}})
				project(id, core.RelayObservationConfigurationUpdated{Key: "model", Value: "opus"})
			}
			project(id, core.RelayObservationCommandStarted{CommandID: "effort", StartedAtMs: 102})

			result := restore(id, cut, []core.CanonicalQueuedPrompt{
				queuedConfig("opus", setConfig("model", "opus")), queuedConfig("effort", setConfig("effort", "high")), queuedPrompt,
			})
			want := []string{"effort", "prompt"}
			if got := queueIDs(result.Canonical.QueuedPrompts); !slices.Equal(got, want) {
				t.Fatalf("%s: queue = %v, want %v", id, got, want)
			}
			seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			if seed.AcceptedConfig["model"] != wantModel {
				t.Fatalf("%s: seeded config = %v, want model=%q", id, seed.AcceptedConfig, wantModel)
			}
			requireConfigResult(id, "opus", true, rejected)
			requireConfigResult(id, "effort", false, false)
		}

		// effort=high, queued at the cut, is removed from the queue after it
		// while model=opus is still in flight when the host is lost. Restore
		// does not send effort again and keeps the removal's rejection, so
		// its waiter returns.
		{
			id := "config-removed-after-cut"
			newSession(id)
			project(id, core.RelayObservationCommandQueued{CommandID: "opus", CreatedAtMs: 100, Command: setConfig("model", "opus")})
			project(id, core.RelayObservationCommandQueued{CommandID: "effort", CreatedAtMs: 100, Command: setConfig("effort", "high")})
			project(id, core.RelayObservationCommandQueued{CommandID: "prompt", CreatedAtMs: 100, Command: promptCommand})
			cut := project(id, core.RelayObservationCommandStarted{CommandID: "opus", StartedAtMs: 101})
			project(id, core.RelayObservationCommandCompleted{
				CommandID: "remove-effort",
				Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"effort"}},
			})

			result := restore(id, cut, []core.CanonicalQueuedPrompt{
				queuedConfig("opus", setConfig("model", "opus")), queuedConfig("effort", setConfig("effort", "high")), queuedPrompt,
			})
			want := []string{"opus", "prompt"}
			if got := queueIDs(result.Canonical.QueuedPrompts); !slices.Equal(got, want) {
				t.Fatalf("%s: queue = %v, want %v", id, got, want)
			}
			requireConfigResult(id, "opus", false, false)
			rejection, done, err := store.LoadConfigResult(id, "effort")
			requireNoError(t, err)
			if want := "the queued configuration change was removed"; !done || rejection == nil || rejection.English() != want {
				got := "none"
				if rejection != nil {
					got = strconv.Quote(rejection.English())
				}
				t.Fatalf("%s: result of effort: done=%v rejection=%s, want the rejection %q", id, done, got, want)
			}
		}

		// model=opus is still in flight at the cut. A restore that opens a
		// fresh native session sends it again above the cut and it
		// settles; the user then sets model=sonnet, and the host is lost
		// before a newer cut. A second restore from the same cut does not
		// send model=opus a third time.
		{
			id := "config-resent-after-restore"
			newSession(id)
			project(id, core.RelayObservationCommandQueued{CommandID: "opus", CreatedAtMs: 100, Command: setConfig("model", "opus")})
			project(id, core.RelayObservationCommandQueued{CommandID: "prompt", CreatedAtMs: 100, Command: promptCommand})
			cut := project(id, core.RelayObservationCommandStarted{CommandID: "opus", StartedAtMs: 101})
			captured := []core.CanonicalQueuedPrompt{queuedConfig("opus", setConfig("model", "opus")), queuedPrompt}

			fields := core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &captured}
			first, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			if got, want := queueIDs(first.Canonical.QueuedPrompts), []string{"opus", "prompt"}; !slices.Equal(got, want) {
				t.Fatalf("%s: first restore queue = %v, want %v", id, got, want)
			}
			firstCut := struct {
				V0 core.CanonicalMailbox
				V1 uint64
			}{V0: first.SeedMailbox, V1: cut}
			requireNoError(t, restoreArchiveProjectionBody(context.Background(), id, &first.Canonical, nil, checkpoint.QueueRestorePolicyDiscard, false, &firstCut, mirrorProjectedResults{}))
			project(id, core.RelayObservationCommandQueued{CommandID: "opus", CreatedAtMs: 200, Command: setConfig("model", "opus")})
			project(id, core.RelayObservationCommandQueued{CommandID: "prompt", CreatedAtMs: 200, Command: promptCommand})
			project(id, core.RelayObservationCommandStarted{CommandID: "opus", StartedAtMs: 201})
			project(id, core.RelayObservationConfigurationUpdated{Key: "model", Value: "opus"})
			project(id, core.RelayObservationCommandCompleted{CommandID: "opus", Outcome: core.RelayCommandOutcomeConfigured{}})
			project(id, core.RelayObservationCommandQueued{CommandID: "sonnet", CreatedAtMs: 202, Command: setConfig("model", "sonnet")})
			project(id, core.RelayObservationCommandStarted{CommandID: "sonnet", StartedAtMs: 203})
			project(id, core.RelayObservationConfigurationUpdated{Key: "model", Value: "sonnet"})
			project(id, core.RelayObservationCommandCompleted{CommandID: "sonnet", Outcome: core.RelayCommandOutcomeConfigured{}})

			second := restore(id, cut, captured)
			if got, want := queueIDs(second.Canonical.QueuedPrompts), []string{"prompt"}; !slices.Equal(got, want) {
				t.Fatalf("%s: second restore queue = %v, want %v", id, got, want)
			}
			seed, err := checkpoint.RelaySeedForRestore(&second.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			if seed.AcceptedConfig["model"] != "sonnet" {
				t.Fatalf("%s: seeded config = %v, want model=sonnet", id, seed.AcceptedConfig)
			}
			requireConfigResult(id, "opus", true, false)
		}
	}

	// Case 1: exact #2133 active-turn prompt_contexts + all four maps across
	// active, still-queued, completed/stale, and set_config entries, plus retry.
	{
		const id = "active-mailbox-2133"
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))

		projection := core.MaterializedSessionEmpty(id)
		const activeID = "api-startup-f161-prompt"
		const queuedID = "queued-prompt-2"
		const setConfigID = "queued-config-3"
		const staleID = "completed-prompt-0"
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   activeID,
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: activeID, StartedAtMs: 100})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   queuedID,
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("follow-up")}},
			CreatedAtMs: 110,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   setConfigID,
			Command:     core.RelayCommandSetConfig{Key: "model", Value: "sonnet"},
			CreatedAtMs: 120,
		})
		requireNoError(t, store.SaveMaterializedSession(&projection))

		existingPending := "existing pending context"
		fields := core.SyncWorkerFields{
			Ordinal: projection.AppliedEventOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					DeliveredEventKeys: map[string]uint64{
						"project-tools-1-started":  31,
						"project-tools-1-finished": 31,
					},
					PromptContexts: map[string]string{
						activeID:    "<untrusted-mailbox-events>tools installed</untrusted-mailbox-events>",
						queuedID:    "<untrusted-mailbox-events>queued mail</untrusted-mailbox-events>",
						staleID:     "stale mail",
						setConfigID: "config mail",
					},
					QuotaInput: core.CanonicalQuotaInput{
						Pending: []json.RawMessage{rawBlock("already-pending")},
						Claimed: map[string][]json.RawMessage{
							activeID: {rawBlock("active-claimed")},
							queuedID: {rawBlock("queued-claimed")},
						},
						Steered: map[string][]json.RawMessage{
							activeID: {rawBlock("active-steered")},
							queuedID: {rawBlock("queued-steered")},
						},
						FrozenPromptContexts: map[string]string{
							activeID: "active-frozen",
							queuedID: "queued-frozen",
						},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
			PendingPromptContext: &existingPending,
		}

		result, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		requireNoError(t, seed.Validate())

		if !result.SettledInterruptedTurn {
			t.Fatalf("expected SettledInterruptedTurn=true")
		}
		if result.Canonical.Mailbox == nil {
			t.Fatalf("expected non-nil canonical mailbox")
		}
		mb := result.Canonical.Mailbox
		if len(mb.PromptContexts) != 1 || mb.PromptContexts[queuedID] != "<untrusted-mailbox-events>queued mail</untrusted-mailbox-events>" {
			t.Fatalf("PromptContexts = %#v, want only %q", mb.PromptContexts, queuedID)
		}
		if len(mb.QuotaInput.Claimed) != 1 || len(mb.QuotaInput.Claimed[queuedID]) != 1 {
			t.Fatalf("Claimed = %#v, want only %q", mb.QuotaInput.Claimed, queuedID)
		}
		if len(mb.QuotaInput.Steered) != 1 || len(mb.QuotaInput.Steered[queuedID]) != 1 {
			t.Fatalf("Steered = %#v, want only %q", mb.QuotaInput.Steered, queuedID)
		}
		if len(mb.QuotaInput.FrozenPromptContexts) != 1 || mb.QuotaInput.FrozenPromptContexts[queuedID] != "queued-frozen" {
			t.Fatalf("FrozenPromptContexts = %#v, want only %q", mb.QuotaInput.FrozenPromptContexts, queuedID)
		}
		wantPending := []json.RawMessage{rawBlock("active-claimed"), rawBlock("active-steered"), rawBlock("already-pending")}
		if len(mb.QuotaInput.Pending) != len(wantPending) {
			t.Fatalf("Pending len = %d, want %d: %s", len(mb.QuotaInput.Pending), len(wantPending), mb.QuotaInput.Pending)
		}
		for i := range wantPending {
			if string(mb.QuotaInput.Pending[i]) != string(wantPending[i]) {
				t.Fatalf("Pending[%d] = %s, want %s", i, mb.QuotaInput.Pending[i], wantPending[i])
			}
		}
		wantCtx := "<untrusted-mailbox-events>tools installed</untrusted-mailbox-events>\n\nactive-frozen\n\nexisting pending context"
		if result.Canonical.PendingPromptContext == nil || *result.Canonical.PendingPromptContext != wantCtx {
			t.Fatalf("PendingPromptContext = %v, want %q", result.Canonical.PendingPromptContext, wantCtx)
		}
		if !mirrorMailboxEqual(result.SeedMailbox, *mb) {
			t.Fatalf("SeedMailbox diverged from Canonical.Mailbox")
		}
		// Caller's fields must not be mutated.
		if _, ok := fields.Mailbox.Mailbox.PromptContexts[activeID]; !ok {
			t.Fatalf("fields.Mailbox.Mailbox.PromptContexts was mutated")
		}

		// Retry after a failed provisioning attempt must stay valid and identical.
		retry, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		requireNoError(t, retry.Canonical.Validate())
		if !mirrorMailboxEqual(retry.SeedMailbox, result.SeedMailbox) {
			t.Fatalf("retry SeedMailbox = %+v, want %+v", retry.SeedMailbox, result.SeedMailbox)
		}
		if retry.Canonical.PendingPromptContext == nil || *retry.Canonical.PendingPromptContext != wantCtx {
			t.Fatalf("retry PendingPromptContext = %v, want %q", retry.Canonical.PendingPromptContext, wantCtx)
		}
	}

	// Case 2: exact #2133 empty-queue active prompt where pruning leaves only
	// DeliveredEventKeys (and steered active turn settling original prompt ID).
	{
		const id = "steered-active-2133"
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))

		projection := core.MaterializedSessionEmpty(id)
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "prompt-1",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("first")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-1", StartedAtMs: 100})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "prompt-2",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("steer")}},
			CreatedAtMs: 110,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandCompleted{
			CommandID: "steer-cmd",
			Outcome:   core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-2"},
		})
		requireNoError(t, store.SaveMaterializedSession(&projection))

		fields := core.SyncWorkerFields{
			Ordinal: projection.AppliedEventOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					PromptContexts: map[string]string{
						"prompt-1": "delivered to active",
						"prompt-2": "delivered to steered",
					},
					QuotaInput: core.CanonicalQuotaInput{
						Steered: map[string][]json.RawMessage{
							"prompt-1": {rawBlock("steered-block")},
						},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}

		result, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		if result.Canonical.Mailbox == nil || len(result.Canonical.Mailbox.PromptContexts) != 0 || len(result.Canonical.Mailbox.QuotaInput.Steered) != 0 {
			t.Fatalf("steered active turn left stale contexts: %+v", result.Canonical.Mailbox)
		}
		if len(result.Canonical.Mailbox.QuotaInput.Pending) != 1 || string(result.Canonical.Mailbox.QuotaInput.Pending[0]) != string(rawBlock("steered-block")) {
			t.Fatalf("steered block not retained in Pending: %s", result.Canonical.Mailbox.QuotaInput.Pending)
		}
		if result.Canonical.PendingPromptContext == nil || *result.Canonical.PendingPromptContext != "delivered to active" {
			t.Fatalf("steered active turn PendingPromptContext = %v, want %q", result.Canonical.PendingPromptContext, "delivered to active")
		}

		retry, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		requireNoError(t, retry.Canonical.Validate())
		if !mirrorMailboxEqual(retry.SeedMailbox, result.SeedMailbox) {
			t.Fatalf("steered retry SeedMailbox mismatch")
		}
	}

	// Case 3: legacy S = F + 1 mirror (pre-rendezvous) hitting synthetic
	// CommandInterrupted at F+1: notification and native-use metadata at F+1
	// must be clamped against original prefix F (never admitted by synthetic
	// frontier F+1), and the settled active turn's claimed input and mailbox
	// context are preserved across first run and retry.
	{
		const id = "worker-ahead-by-one-synthetic-boundary"
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))

		projection := core.MaterializedSessionEmpty(id)
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "prompt-ahead",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-ahead", StartedAtMs: 100})
		requireNoError(t, store.SaveMaterializedSession(&projection))

		originalFrontier := projection.AppliedEventOrdinal
		syntheticOrdinal := originalFrontier + 1
		openedAtSynthetic := syntheticOrdinal
		existingPending := "base-pending-context"
		fields := core.SyncWorkerFields{
			Ordinal: syntheticOrdinal,
			NotificationStack: &core.NotificationStack{
				Revision: syntheticOrdinal,
				Entries: []core.NotificationStackEntry{
					{CompletedOrdinal: 1, CompletedAtMs: 100, Kind: core.NotificationKindImportant},
					{CompletedOrdinal: syntheticOrdinal, CompletedAtMs: 200, Kind: core.NotificationKindImportant},
				},
			},
			NativeUseEvidence: &core.NativeSessionUseEvidence{
				Version:         1,
				NativeSessionID: "native-ahead",
				OpenedOrdinal:   &openedAtSynthetic,
				Usage:           core.NativeSessionUseUnused,
			},
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					PromptContexts: map[string]string{
						"prompt-ahead": "ahead-mail",
					},
					QuotaInput: core.CanonicalQuotaInput{
						Pending: []json.RawMessage{rawBlock("prior-pending")},
						Claimed: map[string][]json.RawMessage{
							"prompt-ahead": {rawBlock("ahead-claimed")},
						},
						Steered: map[string][]json.RawMessage{
							"prompt-ahead": {rawBlock("ahead-steered")},
						},
						FrozenPromptContexts: map[string]string{
							"prompt-ahead": "ahead-frozen",
						},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
			PendingPromptContext: &existingPending,
		}

		for attempt := 0; attempt < 2; attempt++ {
			result, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			requireNoError(t, seed.Validate())
			if result.Canonical.EventFrontier != syntheticOrdinal {
				t.Fatalf("attempt %d: EventFrontier = %d, want %d", attempt, result.Canonical.EventFrontier, syntheticOrdinal)
			}
			if result.Canonical.NotificationStack == nil || result.Canonical.NotificationStack.Revision != originalFrontier || len(result.Canonical.NotificationStack.Entries) != 1 || result.Canonical.NotificationStack.Entries[0].CompletedOrdinal != 1 {
				t.Fatalf("attempt %d: NotificationStack = %+v, want revision %d with only ordinal 1", attempt, result.Canonical.NotificationStack, originalFrontier)
			}
			if result.Canonical.NativeUseEvidence == nil || result.Canonical.NativeUseEvidence.OpenedOrdinal != nil || result.Canonical.NativeUseEvidence.Usage != core.NativeSessionUseUnknown {
				t.Fatalf("attempt %d: NativeUseEvidence = %+v, want nil OpenedOrdinal and Unknown usage", attempt, result.Canonical.NativeUseEvidence)
			}
			if result.Canonical.Mailbox == nil {
				t.Fatalf("attempt %d: expected mailbox with preserved active quota input", attempt)
			}
			mb := result.Canonical.Mailbox
			if len(mb.PromptContexts) != 0 || len(mb.QuotaInput.Claimed) != 0 || len(mb.QuotaInput.Steered) != 0 || len(mb.QuotaInput.FrozenPromptContexts) != 0 {
				t.Fatalf("attempt %d: expected all non-queued command maps pruned, got %+v", attempt, mb)
			}
			wantPending := []json.RawMessage{rawBlock("ahead-claimed"), rawBlock("ahead-steered"), rawBlock("prior-pending")}
			if len(mb.QuotaInput.Pending) != len(wantPending) {
				t.Fatalf("attempt %d: Pending len = %d, want %d: %s", attempt, len(mb.QuotaInput.Pending), len(wantPending), mb.QuotaInput.Pending)
			}
			for i := range wantPending {
				if string(mb.QuotaInput.Pending[i]) != string(wantPending[i]) {
					t.Fatalf("attempt %d: Pending[%d] = %s, want %s", attempt, i, mb.QuotaInput.Pending[i], wantPending[i])
				}
			}
			wantCtx := "ahead-mail\n\nahead-frozen\n\nbase-pending-context"
			if result.Canonical.PendingPromptContext == nil || *result.Canonical.PendingPromptContext != wantCtx {
				t.Fatalf("attempt %d: PendingPromptContext = %v, want %q", attempt, result.Canonical.PendingPromptContext, wantCtx)
			}
		}
	}

	// Case 4: S-authoritative mirrors (fields.QueuedPrompts != nil) start the
	// worker cleanly from S, replace SQLite's queue with S's queue, and
	// re-offer outbox mail accepted after S; legacy mirrors without
	// QueuedPrompts never replay prompts that completed in (S, F].
	{
		// 4a: S idle with queued-at-s; F moved ahead with post-S active and
		// queued prompts + post-S outbox mail. Restore uses S's queue and
		// re-offers post-S mail while keeping F's UI transcript.
		const id = "start-at-s-replaces-queue-and-reoffers-mail"
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))

		projection := core.MaterializedSessionEmpty(id)
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "queued-at-s",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("at-s")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "surviving-at-s",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("still-queued")}},
			CreatedAtMs: 110,
		})
		survivingAcceptedOrdinal := projection.AppliedEventOrdinal
		sOrdinal := projection.AppliedEventOrdinal
		// Advance F beyond S with a new started turn and a post-S queued prompt.
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "queued-at-s", StartedAtMs: 150})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandCompleted{
			CommandID: "queued-at-s",
			Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
		})
		postSCmd := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("after-s")}}
		requireNoError(t, store.SaveMaterializedSession(&projection))
		// Project post-s-queued through store.ApplyProjectionEvent so SQLite
		// records its materialized_accepted_commands row at F just as live
		// projection does.
		loadedBeforePostS, genBeforePostS, err := store.LoadMaterializedSessionWithGeneration(id)
		requireNoError(t, err)
		postSEvent := core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        loadedBeforePostS.AppliedEventOrdinal + 1,
			PreviousDigest: loadedBeforePostS.AppliedEventDigest,
			RecordedAtMs:   200,
			Observation: core.RelayObservationCommandQueued{
				CommandID:   "post-s-queued",
				Command:     postSCmd,
				CreatedAtMs: 200,
			},
		}
		postSDigest, err := core.RelayEventDigest(&postSEvent)
		requireNoError(t, err)
		postSEvent.Digest = postSDigest
		projectedPostS, err := transcript.ProjectRelayEvent(loadedBeforePostS, &postSEvent)
		requireNoError(t, err)
		postSOutcome, err := store.ApplyProjectionEvent(id, genBeforePostS, postSEvent.Ordinal, loadedBeforePostS.AppliedEventDigest, postSEvent.Digest, &projectedPostS.Mutation)
		requireNoError(t, err)
		if postSOutcome != core.ProjectionApplyOutcomeApplied {
			t.Fatalf("post-s-queued apply outcome = %v, want Applied", postSOutcome)
		}
		requireNoError(t, transcript.ApplyCommittedProjectionEvent(&projection, &postSEvent, projectedPostS.Mutation))
		if prePostS, err := store.ActorSubmissionCheckForCommand(id, nil, "post-s-queued", postSCmd); err != nil || prePostS.Command != (store.CommandSubmissionStateAccepted{Value: postSEvent.Ordinal}) {
			t.Fatalf("pre-restore post-s-queued submission = %#v, %v", prePostS.Command, err)
		}

		// Enqueue two outbox events: one delivered at <= S, one accepted after S.
		beforeS := core.MailboxEvent{
			Key:         "peer-before-s",
			Source:      "peer",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyOperatorAway{Request: "before"},
		}
		afterS := core.MailboxEvent{
			Key:         "peer-after-s",
			Source:      "peer",
			Wake:        true,
			CreatedAtMs: 2,
			Body:        core.MailboxEventBodyOperatorAway{Request: "after"},
		}
		beforeJSON, err := json.Marshal(beforeS)
		requireNoError(t, err)
		afterJSON, err := json.Marshal(afterS)
		requireNoError(t, err)
		_, err = store.EnqueuePeerMailboxEvent(beforeS.Key, id, string(beforeJSON), beforeS.Wake, false, "attempt-1")
		requireNoError(t, err)
		_, err = store.EnqueuePeerMailboxEvent(afterS.Key, id, string(afterJSON), afterS.Wake, false, "attempt-2")
		requireNoError(t, err)
		requireNoError(t, store.MarkMailboxEventAcceptedForAttempt(beforeS.Key, core.MailboxCommandID(beforeS.Key), sOrdinal, "attempt-1"))
		requireNoError(t, store.MarkMailboxEventAcceptedForAttempt(afterS.Key, core.MailboxCommandID(afterS.Key), projection.AppliedEventOrdinal, "attempt-2"))
		if preBefore, err := store.MailboxDeliveryStateOf(id, beforeS.Key); err != nil || preBefore != (store.MailboxDeliveryStateAccepted{Value: sOrdinal}) {
			t.Fatalf("pre-restore beforeS state = %#v, %v", preBefore, err)
		}
		if preAfter, err := store.MailboxDeliveryStateOf(id, afterS.Key); err != nil || preAfter != (store.MailboxDeliveryStateAccepted{Value: projection.AppliedEventOrdinal}) {
			t.Fatalf("pre-restore afterS state = %#v, %v", preAfter, err)
		}

		sQueue := []core.CanonicalQueuedPrompt{
			{
				CommandID:  "queued-at-s",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{rawBlock("at-s")},
				QueuedAtMs: 100,
			},
			{
				CommandID:  "surviving-at-s",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{rawBlock("still-queued")},
				QueuedAtMs: 110,
			},
		}
		fields := core.SyncWorkerFields{
			Ordinal:       sOrdinal,
			QueuedPrompts: &sQueue,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					DeliveredEventKeys: map[string]uint64{beforeS.Key: sOrdinal},
					PromptContexts:     map[string]string{"queued-at-s": "mail-for-s"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"queued-at-s": {rawBlock("claimed-for-s")}},
						Steered:              map[string][]json.RawMessage{"queued-at-s": {rawBlock("steered-for-s")}},
						FrozenPromptContexts: map[string]string{"queued-at-s": "frozen-for-s"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}

		result, err := prepareMirrorCanonicalWithFields(id, fields, false)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		requireNoError(t, seed.Validate())
		wantReplayedID := core.MirrorReplayCommandID("queued-at-s")
		if len(result.Canonical.QueuedPrompts) != 2 ||
			result.Canonical.QueuedPrompts[0].CommandID != wantReplayedID ||
			result.Canonical.QueuedPrompts[1].CommandID != "surviving-at-s" {
			t.Fatalf("QueuedPrompts = %+v, want [%q, surviving-at-s]", result.Canonical.QueuedPrompts, wantReplayedID)
		}
		if result.Canonical.Mailbox == nil ||
			result.Canonical.Mailbox.PromptContexts[wantReplayedID] != "mail-for-s" ||
			result.Canonical.Mailbox.QuotaInput.FrozenPromptContexts[wantReplayedID] != "frozen-for-s" ||
			len(result.Canonical.Mailbox.QuotaInput.Claimed[wantReplayedID]) != 1 ||
			len(result.Canonical.Mailbox.QuotaInput.Steered[wantReplayedID]) != 1 {
			t.Fatalf("Mailbox = %+v, want re-keyed entries under %q", result.Canonical.Mailbox, wantReplayedID)
		}

		mirrorCut := struct {
			V0 core.CanonicalMailbox
			V1 uint64
		}{V0: result.SeedMailbox, V1: fields.Ordinal}
		requireNoError(t, restoreArchiveProjectionBody(context.Background(), id, &result.Canonical, nil, checkpoint.QueueRestorePolicyRestore, false, &mirrorCut, mirrorProjectedResults{}))

		reloaded, generation, err := store.LoadMaterializedSessionWithGeneration(id)
		requireNoError(t, err)
		if len(reloaded.QueuedPrompts) != 2 ||
			reloaded.QueuedPrompts[0].CommandID != wantReplayedID ||
			reloaded.QueuedPrompts[1].CommandID != "surviving-at-s" {
			t.Fatalf("SQLite QueuedPrompts after restore = %+v, want [%q, surviving-at-s]", reloaded.QueuedPrompts, wantReplayedID)
		}
		if reloaded.QueuedPrompts[1].AcceptedOrdinal == nil || *reloaded.QueuedPrompts[1].AcceptedOrdinal != survivingAcceptedOrdinal {
			t.Fatalf("surviving-at-s AcceptedOrdinal = %v, want preserved %d", reloaded.QueuedPrompts[1].AcceptedOrdinal, survivingAcceptedOrdinal)
		}
		if postRestorePostS, err := store.ActorSubmissionCheckForCommand(id, nil, "post-s-queued", postSCmd); err != nil || postRestorePostS.Command != (store.CommandSubmissionStatePending{}) {
			t.Fatalf("post-restore post-s-queued submission = %#v, %v; want Pending after receipt invalidation", postRestorePostS.Command, err)
		}
		// Projecting CommandStarted for the replayed prompt on the restored
		// worker must succeed without colliding with user:queued-at-s in SQLite.
		replayStart := core.RelayEvent{
			Format:       core.RelayEventFormatV2,
			Ordinal:      reloaded.AppliedEventOrdinal + 1,
			RecordedAtMs: 500,
			Observation:  core.RelayObservationCommandStarted{CommandID: wantReplayedID, StartedAtMs: 500},
		}
		replayDigest, err := core.RelayEventDigest(&replayStart)
		requireNoError(t, err)
		replayStart.Digest = replayDigest
		projectedReplay, err := transcript.ProjectRelayEvent(reloaded, &replayStart)
		requireNoError(t, err)
		replayOutcome, err := store.ApplyProjectionEvent(id, generation, replayStart.Ordinal, reloaded.AppliedEventDigest, replayStart.Digest, &projectedReplay.Mutation)
		requireNoError(t, err)
		if replayOutcome != core.ProjectionApplyOutcomeApplied {
			t.Fatalf("replay CommandStarted outcome = %v, want Applied", replayOutcome)
		}
		afterState, err := store.MailboxDeliveryStateOf(id, afterS.Key)
		requireNoError(t, err)
		if afterState != (store.MailboxDeliveryStatePending{}) {
			t.Fatalf("post-S mail state = %#v, want Pending (re-offered)", afterState)
		}
		beforeState, err := store.MailboxDeliveryStateOf(id, beforeS.Key)
		requireNoError(t, err)
		if beforeState != (store.MailboxDeliveryStateAccepted{Value: sOrdinal}) {
			t.Fatalf("pre-S mail state = %#v, want Accepted(%d)", beforeState, sOrdinal)
		}

		// 4a-wake: queued mailbox wake at S that started in (S, F] (producing
		// harness-turn:<id>) must receive a distinct valid mailbox-wake ID that
		// projects cleanly without colliding in upsertTranscriptItem.
		{
			const idWake = "start-at-s-wake-replay-distinct-id"
			sessionWake := store.CheckpointTestSession(idWake)
			stateWake := core.NewStateState()
			stateWake.Sessions.Insert(idWake, sessionWake)
			requireNoError(t, store.SaveState(&stateWake))

			wakeID := core.GeneratedPromptMailboxWake.CommandID("01234567")
			projWake := core.MaterializedSessionEmpty(idWake)
			mirrorCanonicalApply(t, &projWake, core.RelayObservationCommandQueued{
				CommandID:   wakeID,
				Command:     core.RelayCommandMailboxWake{Events: []core.MailboxEvent{beforeS}},
				CreatedAtMs: 100,
			})
			sWakeOrdinal := projWake.AppliedEventOrdinal
			mirrorCanonicalApply(t, &projWake, core.RelayObservationCommandStarted{CommandID: wakeID, StartedAtMs: 150})
			mirrorCanonicalApply(t, &projWake, core.RelayObservationCommandCompleted{
				CommandID: wakeID,
				Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
			})
			requireNoError(t, store.SaveMaterializedSession(&projWake))

			sWakeQueue := []core.CanonicalQueuedPrompt{{
				CommandID:  wakeID,
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{},
				QueuedAtMs: 100,
			}}
			fieldsWake := core.SyncWorkerFields{
				Ordinal:       sWakeOrdinal,
				QueuedPrompts: &sWakeQueue,
				Mailbox: core.CheckpointMailboxRead{
					Mailbox:     core.CanonicalMailbox{},
					WakePrompts: map[string][]json.RawMessage{wakeID: {rawBlock("wake-body")}},
				},
			}
			resWake, err := prepareMirrorCanonicalWithFields(idWake, fieldsWake, false)
			requireNoError(t, err)
			requireNoError(t, resWake.Canonical.Validate())
			if len(resWake.Canonical.QueuedPrompts) != 1 {
				t.Fatalf("wake QueuedPrompts = %+v, want 1", resWake.Canonical.QueuedPrompts)
			}
			replayedWakeID := resWake.Canonical.QueuedPrompts[0].CommandID
			if replayedWakeID == wakeID || !core.CarriesMailboxWake(replayedWakeID) || !core.ValidCommandID(replayedWakeID) {
				t.Fatalf("replayedWakeID = %q (from %q), want distinct valid mailbox-wake ID", replayedWakeID, wakeID)
			}
			wakeCut := struct {
				V0 core.CanonicalMailbox
				V1 uint64
			}{V0: resWake.SeedMailbox, V1: fieldsWake.Ordinal}
			requireNoError(t, restoreArchiveProjectionBody(context.Background(), idWake, &resWake.Canonical, nil, checkpoint.QueueRestorePolicyRestore, false, &wakeCut, mirrorProjectedResults{}))
			reloadedWake, wakeGen, err := store.LoadMaterializedSessionWithGeneration(idWake)
			requireNoError(t, err)
			wakeStart := core.RelayEvent{
				Format:       core.RelayEventFormatV2,
				Ordinal:      reloadedWake.AppliedEventOrdinal + 1,
				RecordedAtMs: 600,
				Observation:  core.RelayObservationCommandStarted{CommandID: replayedWakeID, StartedAtMs: 600},
			}
			wakeDigest, err := core.RelayEventDigest(&wakeStart)
			requireNoError(t, err)
			wakeStart.Digest = wakeDigest
			projWakeStart, err := transcript.ProjectRelayEvent(reloadedWake, &wakeStart)
			requireNoError(t, err)
			wakeOutcome, err := store.ApplyProjectionEvent(idWake, wakeGen, wakeStart.Ordinal, reloadedWake.AppliedEventDigest, wakeStart.Digest, &projWakeStart.Mutation)
			requireNoError(t, err)
			if wakeOutcome != core.ProjectionApplyOutcomeApplied {
				t.Fatalf("wake replay CommandStarted outcome = %v, want Applied", wakeOutcome)
			}
		}

		// 4a-ids: 128-byte colliding IDs and digit-ordinal retry/restart IDs
		// mint valid, producer-preserving, non-colliding IDs.
		{
			longID := core.GeneratedPromptMailboxWake.CommandID(strings.Repeat("a", 128-len(core.GeneratedPromptMailboxWake.Prefix())))
			if len(longID) != 128 || !core.ValidCommandID(longID) {
				t.Fatalf("fixture longID len=%d valid=%v", len(longID), core.ValidCommandID(longID))
			}
			retryID := core.GeneratedPromptServerRetry.CommandID(7)
			quotaID := core.GeneratedPromptQuotaRetry.CommandID(9)
			restartID := core.RestartContinuationID("original-prompt-1")
			assignID := core.GeneratedPromptSubagentSpawnID("req-assign-1")
			reminderID := core.HandbackReminderCommandID(42)
			holdID := core.HoldFollowUpCommandID(core.HoldFollowUpKindProcessesExited, 77)
			projIDs := core.MaterializedSessionEmpty("id-minting")
			for idx, cid := range []string{longID, retryID, quotaID, restartID, assignID, reminderID, holdID} {
				projIDs.Transcript = append(projIDs.Transcript, &core.TranscriptItem{
					Position: uint64(idx + 1),
					StableID: "user:" + cid,
					Body:     core.TranscriptBodyUser{},
				})
			}
			queuedIDs := []core.CanonicalQueuedPrompt{
				{CommandID: longID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: retryID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: quotaID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: restartID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: assignID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: reminderID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
				{CommandID: holdID, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}},
			}
			dedupeMirrorReplayQueuedPrompts(&projIDs, queuedIDs, nil, "")
			if got := queuedIDs[0].CommandID; got == longID || !core.ValidCommandID(got) || !core.CarriesMailboxWake(got) || !isMirrorReplayAlias(got, longID) {
				t.Fatalf("longID minted %q", got)
			}
			// Provider/quota retries must NOT be wrapped in RestartContinuation
			// (which replaces their captured payload with RestartRecoveryNote),
			// while still remaining generated harness prompts with their ordinal.
			capturedPayload := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("captured retry input")}}
			if got := queuedIDs[1].CommandID; got == retryID || !core.ValidCommandID(got) || core.IsRestartContinuation(got) || !core.IsGeneratedPrompt(got) || !isMirrorReplayAlias(got, retryID) {
				t.Fatalf("retryID minted %q", got)
			} else if ord, ok := core.GeneratedPromptServerRetry.RetryOrdinal(got); !ok || ord != 7 {
				t.Fatalf("retryID %q lost ordinal: (%d, %v)", got, ord, ok)
			} else if blocks, ok := core.RelayCommandPromptBlocksForCommand(capturedPayload, got); !ok || len(blocks) != 1 || blocks[0].Text == nil || blocks[0].Text.Text != "captured retry input" {
				t.Fatalf("retryID %q substituted payload: %+v", got, blocks)
			}
			if got := queuedIDs[2].CommandID; got == quotaID || !core.ValidCommandID(got) || core.IsRestartContinuation(got) || !core.IsGeneratedPrompt(got) || !isMirrorReplayAlias(got, quotaID) {
				t.Fatalf("quotaID minted %q", got)
			} else if blocks, ok := core.RelayCommandPromptBlocksForCommand(capturedPayload, got); !ok || len(blocks) != 1 || blocks[0].Text == nil || blocks[0].Text.Text != "captured retry input" {
				t.Fatalf("quotaID %q substituted payload: %+v", got, blocks)
			}
			if got := queuedIDs[3].CommandID; got == restartID || !core.ValidCommandID(got) || !core.IsRestartContinuation(got) || core.CarriedCommand(got) != "original-prompt-1" || !isMirrorReplayAlias(got, restartID) {
				t.Fatalf("restartID minted %q", got)
			}
			if got := queuedIDs[4].CommandID; got == assignID || !core.ValidCommandID(got) || !core.GeneratedPromptIsSubagentAssignment(got) || !core.ReportAnswers(got, assignID) || !isMirrorReplayAlias(got, assignID) {
				t.Fatalf("assignID minted %q", got)
			} else if restarted := core.RestartContinuationID(got); restarted == core.RestartContinuationID(assignID) || !core.ValidCommandID(restarted) || !core.ReportAnswers(restarted, assignID) {
				t.Fatalf("restarted assign replay %q collided or lost identity", restarted)
			}
			if got := queuedIDs[5].CommandID; got == reminderID || !core.ValidCommandID(got) || !isMirrorReplayAlias(got, reminderID) {
				t.Fatalf("reminderID minted %q", got)
			} else if ord, ok := core.RemindedTurnOrdinal(got); !ok || ord != 42 {
				t.Fatalf("reminderID %q lost ordinal: (%d, %v)", got, ord, ok)
			}
			if got := queuedIDs[6].CommandID; got == holdID || !core.ValidCommandID(got) || !isMirrorReplayAlias(got, holdID) {
				t.Fatalf("holdID minted %q", got)
			} else if kind, ord, ok := core.HoldFollowUpOf(got); !ok || kind != core.HoldFollowUpKindProcessesExited || ord != 77 {
				t.Fatalf("holdID %q lost hold classification: (%v, %d, %v)", got, kind, ord, ok)
			}
		}

		// 4b: S captured mid-turn on prompt-s; in (S, F] prompt-s finished on
		// the old host, but restore rolls harness/git back to S so prompt-s's
		// carried input and claimed mail are restored cleanly across retries.
		const idMid = "start-at-s-mid-turn-with-later-f"
		sessionMid := store.CheckpointTestSession(idMid)
		stateMid := core.NewStateState()
		stateMid.Sessions.Insert(idMid, sessionMid)
		requireNoError(t, store.SaveState(&stateMid))

		projMid := core.MaterializedSessionEmpty(idMid)
		mirrorCanonicalApply(t, &projMid, core.RelayObservationCommandQueued{
			CommandID:   "prompt-s",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("at-s")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projMid, core.RelayObservationCommandStarted{CommandID: "prompt-s", StartedAtMs: 100})
		sMidOrdinal := projMid.AppliedEventOrdinal
		mirrorCanonicalApply(t, &projMid, core.RelayObservationCommandCompleted{
			CommandID: "prompt-s",
			Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
		})
		requireNoError(t, store.SaveMaterializedSession(&projMid))

		emptyQueue := []core.CanonicalQueuedPrompt{}
		activeS := "prompt-s"
		fieldsMid := core.SyncWorkerFields{
			Ordinal:        sMidOrdinal,
			QueuedPrompts:  &emptyQueue,
			ActivePromptID: &activeS,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					PromptContexts: map[string]string{"prompt-s": "mail-s"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-s": {rawBlock("claimed-s")}},
						Steered:              map[string][]json.RawMessage{"prompt-s": {rawBlock("steered-s")}},
						FrozenPromptContexts: map[string]string{"prompt-s": "frozen-s"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}
		for attempt := 0; attempt < 2; attempt++ {
			res, err := prepareMirrorCanonicalWithFields(idMid, fieldsMid, false)
			requireNoError(t, err)
			requireNoError(t, res.Canonical.Validate())
			if len(res.Canonical.QueuedPrompts) != 0 {
				t.Fatalf("attempt %d: QueuedPrompts = %+v, want empty", attempt, res.Canonical.QueuedPrompts)
			}
			if res.Canonical.Mailbox == nil || len(res.Canonical.Mailbox.QuotaInput.Pending) != 2 {
				t.Fatalf("attempt %d: Pending = %+v, want 2 retained blocks", attempt, res.Canonical.Mailbox)
			}
			if res.Canonical.PendingPromptContext == nil || *res.Canonical.PendingPromptContext != "mail-s\n\nfrozen-s" {
				t.Fatalf("attempt %d: PendingPromptContext = %v, want %q", attempt, res.Canonical.PendingPromptContext, "mail-s\n\nfrozen-s")
			}
		}

		// 4b-wake: active mailbox wake at S whose rendered mail was exported in
		// PromptContexts[wakeID] moves into PendingPromptContext and clears
		// PromptContexts so canonical validation passes and the mail survives.
		{
			const idActiveWake = "start-at-s-active-wake-mail"
			sessionAW := store.CheckpointTestSession(idActiveWake)
			stateAW := core.NewStateState()
			stateAW.Sessions.Insert(idActiveWake, sessionAW)
			requireNoError(t, store.SaveState(&stateAW))

			wakeID := core.GeneratedPromptMailboxWake.CommandID("active123")
			projAW := core.MaterializedSessionEmpty(idActiveWake)
			mirrorCanonicalApply(t, &projAW, core.RelayObservationCommandQueued{
				CommandID:   wakeID,
				Command:     core.RelayCommandMailboxWake{Events: []core.MailboxEvent{beforeS}},
				CreatedAtMs: 100,
			})
			mirrorCanonicalApply(t, &projAW, core.RelayObservationCommandStarted{CommandID: wakeID, StartedAtMs: 100})
			sAWOrdinal := projAW.AppliedEventOrdinal
			requireNoError(t, store.SaveMaterializedSession(&projAW))

			emptyAW := []core.CanonicalQueuedPrompt{}
			fieldsAW := core.SyncWorkerFields{
				Ordinal:        sAWOrdinal,
				QueuedPrompts:  &emptyAW,
				ActivePromptID: &wakeID,
				Mailbox: core.CheckpointMailboxRead{
					Mailbox: core.CanonicalMailbox{
						DeliveredEventKeys: map[string]uint64{beforeS.Key: sAWOrdinal},
						PromptContexts:     map[string]string{wakeID: core.RenderMailboxEvents([]core.MailboxEvent{beforeS})},
					},
					WakePrompts: map[string][]json.RawMessage{},
				},
			}
			resAW, err := prepareMirrorCanonicalWithFields(idActiveWake, fieldsAW, false)
			requireNoError(t, err)
			requireNoError(t, resAW.Canonical.Validate())
			wantWakeText := core.RenderMailboxEvents([]core.MailboxEvent{beforeS})
			if resAW.Canonical.PendingPromptContext == nil || *resAW.Canonical.PendingPromptContext != wantWakeText {
				t.Fatalf("active wake PendingPromptContext = %v, want %q", resAW.Canonical.PendingPromptContext, wantWakeText)
			}
			if resAW.Canonical.Mailbox != nil && len(resAW.Canonical.Mailbox.PromptContexts) != 0 {
				t.Fatalf("active wake PromptContexts = %+v, want pruned", resAW.Canonical.Mailbox.PromptContexts)
			}
		}

		// 4c: Legacy mirror (QueuedPrompts == nil) where prompt-done completed
		// normally in (S, F] must NOT replay prompt-done's consumed input.
		const idLegacy = "legacy-s-lt-f-completed-not-replayed"
		sessionLegacy := store.CheckpointTestSession(idLegacy)
		stateLegacy := core.NewStateState()
		stateLegacy.Sessions.Insert(idLegacy, sessionLegacy)
		requireNoError(t, store.SaveState(&stateLegacy))

		projLegacy := core.MaterializedSessionEmpty(idLegacy)
		mirrorCanonicalApply(t, &projLegacy, core.RelayObservationCommandQueued{
			CommandID:   "prompt-done",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("done")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projLegacy, core.RelayObservationCommandStarted{CommandID: "prompt-done", StartedAtMs: 100})
		sLegacyOrdinal := projLegacy.AppliedEventOrdinal
		mirrorCanonicalApply(t, &projLegacy, core.RelayObservationCommandCompleted{
			CommandID: "prompt-done",
			Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
		})
		requireNoError(t, store.SaveMaterializedSession(&projLegacy))

		fieldsLegacy := core.SyncWorkerFields{
			Ordinal: sLegacyOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					PromptContexts: map[string]string{"prompt-done": "old-mail"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-done": {rawBlock("consumed-claimed")}},
						Steered:              map[string][]json.RawMessage{"prompt-done": {rawBlock("consumed-steered")}},
						FrozenPromptContexts: map[string]string{"prompt-done": "consumed-frozen"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}
		resLegacy, err := prepareMirrorCanonicalWithFields(idLegacy, fieldsLegacy, false)
		requireNoError(t, err)
		requireNoError(t, resLegacy.Canonical.Validate())
		if resLegacy.Canonical.Mailbox != nil {
			t.Fatalf("legacy completed turn must not replay consumed input, got %+v", resLegacy.Canonical.Mailbox)
		}
		if resLegacy.Canonical.PendingPromptContext != nil {
			t.Fatalf("legacy completed turn must not carry frozen/mail context, got %q", *resLegacy.Canonical.PendingPromptContext)
		}

		// 4d + 4e: Legacy mirror (QueuedPrompts == nil) where prompt-int was
		// interrupted in (S, F] with no continuation queued must preserve its
		// claimed mail/quota context into PendingPromptContext / QuotaInput.Pending
		// (both on the initial restore and on a retry after settlement).
		const idLegacyInt = "legacy-s-lt-f-interrupted-preserved"
		sessionLegacyInt := store.CheckpointTestSession(idLegacyInt)
		stateLegacyInt := core.NewStateState()
		stateLegacyInt.Sessions.Insert(idLegacyInt, sessionLegacyInt)
		requireNoError(t, store.SaveState(&stateLegacyInt))

		projLegacyInt := core.MaterializedSessionEmpty(idLegacyInt)
		mirrorCanonicalApply(t, &projLegacyInt, core.RelayObservationCommandQueued{
			CommandID:   "prompt-int",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projLegacyInt, core.RelayObservationCommandStarted{CommandID: "prompt-int", StartedAtMs: 100})
		sLegacyIntOrdinal := projLegacyInt.AppliedEventOrdinal
		mirrorCanonicalApply(t, &projLegacyInt, core.RelayObservationCommandInterrupted{
			CommandID: "prompt-int",
			Command:   core.RelayCommandKindPrompt,
			Message:   "interrupted before loss",
		})
		requireNoError(t, store.SaveMaterializedSession(&projLegacyInt))

		fieldsLegacyInt := core.SyncWorkerFields{
			Ordinal: sLegacyIntOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					DeliveredEventKeys: map[string]uint64{"peer-msg-int": sLegacyIntOrdinal},
					PromptContexts:     map[string]string{"prompt-int": "interrupted-mail"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-int": {rawBlock("int-claimed")}},
						Steered:              map[string][]json.RawMessage{"prompt-int": {rawBlock("int-steered")}},
						FrozenPromptContexts: map[string]string{"prompt-int": "int-frozen"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}
		for attempt := 1; attempt <= 2; attempt++ {
			resLegacyInt, err := prepareMirrorCanonicalWithFields(idLegacyInt, fieldsLegacyInt, false)
			requireNoError(t, err)
			requireNoError(t, resLegacyInt.Canonical.Validate())
			wantCtx := "interrupted-mail\n\nint-frozen"
			if resLegacyInt.Canonical.PendingPromptContext == nil || *resLegacyInt.Canonical.PendingPromptContext != wantCtx {
				t.Fatalf("attempt %d: PendingPromptContext = %v, want %q", attempt, resLegacyInt.Canonical.PendingPromptContext, wantCtx)
			}
			if resLegacyInt.Canonical.Mailbox == nil || len(resLegacyInt.Canonical.Mailbox.QuotaInput.Pending) != 2 {
				t.Fatalf("attempt %d: QuotaInput.Pending = %+v, want 2 blocks", attempt, resLegacyInt.Canonical.Mailbox)
			}
			if len(resLegacyInt.Canonical.Mailbox.PromptContexts) != 0 {
				t.Fatalf("attempt %d: PromptContexts = %+v, want pruned", attempt, resLegacyInt.Canonical.Mailbox.PromptContexts)
			}
		}

		// 4f: Legacy mirror where prompt-cont was interrupted in (S, F] and its
		// restart continuation is already queued must re-key captured context
		// onto the queued continuation rather than leaking it onto another prompt.
		const idLegacyCont = "legacy-s-lt-f-interrupted-continuation"
		sessionLegacyCont := store.CheckpointTestSession(idLegacyCont)
		stateLegacyCont := core.NewStateState()
		stateLegacyCont.Sessions.Insert(idLegacyCont, sessionLegacyCont)
		requireNoError(t, store.SaveState(&stateLegacyCont))

		projLegacyCont := core.MaterializedSessionEmpty(idLegacyCont)
		mirrorCanonicalApply(t, &projLegacyCont, core.RelayObservationCommandQueued{
			CommandID:   "prompt-cont",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projLegacyCont, core.RelayObservationCommandStarted{CommandID: "prompt-cont", StartedAtMs: 100})
		sLegacyContOrdinal := projLegacyCont.AppliedEventOrdinal
		contID := core.RestartContinuationID("prompt-cont")
		reasonRestart := core.OutcomeReasonWorkerRestarted
		mirrorCanonicalApply(t, &projLegacyCont, core.RelayObservationCommandInterrupted{
			CommandID:      "prompt-cont",
			Command:        core.RelayCommandKindPrompt,
			Message:        "worker restarted",
			Reason:         &reasonRestart,
			ContinuationID: &contID,
		})
		requireNoError(t, store.SaveMaterializedSession(&projLegacyCont))

		fieldsLegacyCont := core.SyncWorkerFields{
			Ordinal: sLegacyContOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					DeliveredEventKeys: map[string]uint64{"peer-msg-cont": sLegacyContOrdinal},
					PromptContexts:     map[string]string{"prompt-cont": "cont-mail"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-cont": {rawBlock("cont-claimed")}},
						FrozenPromptContexts: map[string]string{"prompt-cont": "cont-frozen"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}
		resLegacyCont, err := prepareMirrorCanonicalWithFields(idLegacyCont, fieldsLegacyCont, false)
		requireNoError(t, err)
		requireNoError(t, resLegacyCont.Canonical.Validate())
		if resLegacyCont.Canonical.PendingPromptContext != nil {
			t.Fatalf("queued continuation should hold its own mail context, got PendingPromptContext %q", *resLegacyCont.Canonical.PendingPromptContext)
		}
		if resLegacyCont.Canonical.Mailbox == nil ||
			resLegacyCont.Canonical.Mailbox.PromptContexts[contID] != "cont-mail" ||
			resLegacyCont.Canonical.Mailbox.QuotaInput.FrozenPromptContexts[contID] != "cont-frozen" ||
			len(resLegacyCont.Canonical.Mailbox.QuotaInput.Claimed[contID]) != 1 {
			t.Fatalf("continuation mailbox = %+v, want re-keyed under %q", resLegacyCont.Canonical.Mailbox, contID)
		}

		// 4g: Legacy mirror where prompt-run was interrupted in (S, F] and its
		// restart continuation ALREADY STARTED before target loss must still
		// carry prompt-run's captured mail/quota context into PendingPromptContext
		// across both initial restore and retry.
		const idLegacyRunningCont = "legacy-s-lt-f-running-continuation"
		sessionLegacyRunningCont := store.CheckpointTestSession(idLegacyRunningCont)
		stateLegacyRunningCont := core.NewStateState()
		stateLegacyRunningCont.Sessions.Insert(idLegacyRunningCont, sessionLegacyRunningCont)
		requireNoError(t, store.SaveState(&stateLegacyRunningCont))

		projLegacyRunningCont := core.MaterializedSessionEmpty(idLegacyRunningCont)
		mirrorCanonicalApply(t, &projLegacyRunningCont, core.RelayObservationCommandQueued{
			CommandID:   "prompt-run",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projLegacyRunningCont, core.RelayObservationCommandStarted{CommandID: "prompt-run", StartedAtMs: 100})
		sLegacyRunningContOrdinal := projLegacyRunningCont.AppliedEventOrdinal
		runContID := core.RestartContinuationID("prompt-run")
		mirrorCanonicalApply(t, &projLegacyRunningCont, core.RelayObservationCommandInterrupted{
			CommandID:      "prompt-run",
			Command:        core.RelayCommandKindPrompt,
			Message:        "worker restarted",
			Reason:         &reasonRestart,
			ContinuationID: &runContID,
		})
		mirrorCanonicalApply(t, &projLegacyRunningCont, core.RelayObservationCommandStarted{CommandID: runContID, StartedAtMs: 200})
		requireNoError(t, store.SaveMaterializedSession(&projLegacyRunningCont))

		fieldsLegacyRunningCont := core.SyncWorkerFields{
			Ordinal: sLegacyRunningContOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					DeliveredEventKeys: map[string]uint64{"peer-msg-run": sLegacyRunningContOrdinal},
					PromptContexts:     map[string]string{"prompt-run": "running-cont-mail"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-run": {rawBlock("run-claimed")}},
						FrozenPromptContexts: map[string]string{"prompt-run": "run-frozen"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}
		for attempt := 1; attempt <= 2; attempt++ {
			resLegacyRunningCont, err := prepareMirrorCanonicalWithFields(idLegacyRunningCont, fieldsLegacyRunningCont, false)
			requireNoError(t, err)
			requireNoError(t, resLegacyRunningCont.Canonical.Validate())
			wantCtx := "running-cont-mail\n\nrun-frozen"
			if resLegacyRunningCont.Canonical.PendingPromptContext == nil || *resLegacyRunningCont.Canonical.PendingPromptContext != wantCtx {
				t.Fatalf("attempt %d: PendingPromptContext = %v, want %q", attempt, resLegacyRunningCont.Canonical.PendingPromptContext, wantCtx)
			}
			if resLegacyRunningCont.Canonical.Mailbox == nil || len(resLegacyRunningCont.Canonical.Mailbox.QuotaInput.Pending) != 1 {
				t.Fatalf("attempt %d: QuotaInput.Pending = %+v, want 1 block", attempt, resLegacyRunningCont.Canonical.Mailbox)
			}
			if len(resLegacyRunningCont.Canonical.Mailbox.PromptContexts) != 0 {
				t.Fatalf("attempt %d: PromptContexts = %+v, want pruned", attempt, resLegacyRunningCont.Canonical.Mailbox.PromptContexts)
			}
		}
	}

	// Case 5: real worker SessionRestarted at F is never misidentified as a
	// prior synthetic mirror settlement (both aligned S == F and stale S == F-1),
	// whereas a synthetic autonomous SessionRestarted is recognized by its V2
	// digest on retry without double-settling or downgrading S == original F.
	{
		// 5a: real worker restart at F with aligned S == F and stale S == F-1.
		for _, tc := range []struct {
			id             string
			stale          bool
			wantDowngraded bool
			wantUsage      core.NativeSessionUse
		}{
			{"real-restart-aligned", false, false, core.NativeSessionUseUnused},
			{"real-restart-stale", true, true, core.NativeSessionUseUnknown},
		} {
			session := store.CheckpointTestSession(tc.id)
			state := core.NewStateState()
			state.Sessions.Insert(tc.id, session)
			requireNoError(t, store.SaveState(&state))

			projection := core.MaterializedSessionEmpty(tc.id)
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
				CommandID:   "prompt-1",
				Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
				CreatedAtMs: 100,
			})
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-1", StartedAtMs: 100})
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandCompleted{
				CommandID: "prompt-1",
				Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
			})
			mirrorCanonicalApply(t, &projection, core.RelayObservationSessionRestarted{})
			requireNoError(t, store.SaveMaterializedSession(&projection))

			frontier := projection.AppliedEventOrdinal
			ordinal := frontier
			if tc.stale {
				ordinal = frontier - 1
			}
			opened := uint64(1)
			fields := core.SyncWorkerFields{
				Ordinal: ordinal,
				NotificationStack: &core.NotificationStack{
					Revision: frontier,
					Entries: []core.NotificationStackEntry{
						{CompletedOrdinal: 3, CompletedAtMs: 100, Kind: core.NotificationKindImportant},
					},
				},
				NativeUseEvidence: &core.NativeSessionUseEvidence{
					Version:         1,
					NativeSessionID: "native-real-restart",
					OpenedOrdinal:   &opened,
					Usage:           core.NativeSessionUseUnused,
				},
			}
			result, err := prepareMirrorCanonicalWithFields(tc.id, fields, false)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			if result.Canonical.EventFrontier != frontier {
				t.Fatalf("%s: EventFrontier = %d, want %d", tc.id, result.Canonical.EventFrontier, frontier)
			}
			if result.EvidenceDowngraded != tc.wantDowngraded {
				t.Fatalf("%s: EvidenceDowngraded = %v, want %v", tc.id, result.EvidenceDowngraded, tc.wantDowngraded)
			}
			if result.Canonical.NativeUseEvidence == nil || result.Canonical.NativeUseEvidence.Usage != tc.wantUsage {
				t.Fatalf("%s: NativeUseEvidence = %+v, want usage %v", tc.id, result.Canonical.NativeUseEvidence, tc.wantUsage)
			}
			if result.Canonical.NotificationStack == nil || result.Canonical.NotificationStack.Revision != frontier || len(result.Canonical.NotificationStack.Entries) != 1 {
				t.Fatalf("%s: NotificationStack = %+v, want revision %d with 1 entry", tc.id, result.Canonical.NotificationStack, frontier)
			}
		}

		// 5b: synthetic autonomous restart at F+1 with aligned S == original F
		// (plus a lingering pending tool from an earlier completed turn): retry
		// recognizes the V2 digest, preserves Unused, and does not append F+2.
		{
			const id = "synthetic-autonomous-aligned-retry"
			session := store.CheckpointTestSession(id)
			state := core.NewStateState()
			state.Sessions.Insert(id, session)
			requireNoError(t, store.SaveState(&state))

			projection := core.MaterializedSessionEmpty(id)
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
				CommandID:   "prompt-old",
				Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("old")}},
				CreatedAtMs: 100,
			})
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-old", StartedAtMs: 100})
			mirrorCanonicalApply(t, &projection, core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
				Kind:     acpschema.SessionUpdateKindToolCall,
				ToolCall: &acpschema.ToolCall{ToolCallID: "old-pending-tool", Title: "old"},
			}})
			mirrorCanonicalApply(t, &projection, core.RelayObservationCommandCompleted{
				CommandID: "prompt-old",
				Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
			})
			mirrorCanonicalApply(t, &projection, core.RelayObservationHarnessTurnStarted{StartedAtMs: 200})
			requireNoError(t, store.SaveMaterializedSession(&projection))

			originalFrontier := projection.AppliedEventOrdinal
			opened := uint64(1)
			fields := core.SyncWorkerFields{
				Ordinal: originalFrontier,
				NativeUseEvidence: &core.NativeSessionUseEvidence{
					Version:         1,
					NativeSessionID: "native-auto-aligned",
					OpenedOrdinal:   &opened,
					Usage:           core.NativeSessionUseUnused,
				},
			}
			for attempt := 0; attempt < 2; attempt++ {
				result, err := prepareMirrorCanonicalWithFields(id, fields, false)
				requireNoError(t, err)
				requireNoError(t, result.Canonical.Validate())
				if result.Canonical.EventFrontier != originalFrontier+1 {
					t.Fatalf("attempt %d: EventFrontier = %d, want %d", attempt, result.Canonical.EventFrontier, originalFrontier+1)
				}
				if result.EvidenceDowngraded {
					t.Fatalf("attempt %d: expected EvidenceDowngraded=false", attempt)
				}
				if result.Canonical.NativeUseEvidence == nil || result.Canonical.NativeUseEvidence.Usage != core.NativeSessionUseUnused {
					t.Fatalf("attempt %d: NativeUseEvidence = %+v, want Unused", attempt, result.Canonical.NativeUseEvidence)
				}
			}
		}

		// 5c: synthetic autonomous restart at F+1 with legacy S == F+1 clamps
		// worker metadata at F+1 on both first call and retry.
		{
			const id = "worker-ahead-autonomous-restart"
			session := store.CheckpointTestSession(id)
			state := core.NewStateState()
			state.Sessions.Insert(id, session)
			requireNoError(t, store.SaveState(&state))

			projection := core.MaterializedSessionEmpty(id)
			mirrorCanonicalApply(t, &projection, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100})
			requireNoError(t, store.SaveMaterializedSession(&projection))

			originalFrontier := projection.AppliedEventOrdinal
			syntheticOrdinal := originalFrontier + 1
			openedAtSynthetic := syntheticOrdinal
			fields := core.SyncWorkerFields{
				Ordinal: syntheticOrdinal,
				NotificationStack: &core.NotificationStack{
					Revision: syntheticOrdinal,
					Entries: []core.NotificationStackEntry{
						{CompletedOrdinal: syntheticOrdinal, CompletedAtMs: 200, Kind: core.NotificationKindImportant},
					},
				},
				NativeUseEvidence: &core.NativeSessionUseEvidence{
					Version:         1,
					NativeSessionID: "native-auto",
					OpenedOrdinal:   &openedAtSynthetic,
					Usage:           core.NativeSessionUseUnused,
				},
			}

			for attempt := 0; attempt < 2; attempt++ {
				result, err := prepareMirrorCanonicalWithFields(id, fields, false)
				requireNoError(t, err)
				requireNoError(t, result.Canonical.Validate())
				if result.Canonical.NotificationStack == nil || result.Canonical.NotificationStack.Revision != originalFrontier || len(result.Canonical.NotificationStack.Entries) != 0 {
					t.Fatalf("attempt %d: autonomous NotificationStack = %+v, want revision %d with 0 entries", attempt, result.Canonical.NotificationStack, originalFrontier)
				}
				if result.Canonical.NativeUseEvidence == nil || result.Canonical.NativeUseEvidence.OpenedOrdinal != nil || result.Canonical.NativeUseEvidence.Usage != core.NativeSessionUseUnknown {
					t.Fatalf("attempt %d: autonomous NativeUseEvidence = %+v, want nil OpenedOrdinal and Unknown usage", attempt, result.Canonical.NativeUseEvidence)
				}
			}
		}
	}
}

// mirrorMailboxEqual is the `==` of Rust's `CanonicalMailbox`: maps and
// vectors compare by content, whether empty or absent.
func mirrorMailboxEqual(left, right core.CanonicalMailbox) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func TestMoveConfirmationMatchesLaggingMirrorQueue(t *testing.T) {
	const child = "MJ_MOVE_CONFIRM_MIRROR_QUEUE_CHILD"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)

	const id = "move-lagging-mirror-queue"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateClosing
	session.TargetTemplateID = "source-host"
	session.LastProfile = "claude"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), "worker", id)}

	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config.Targets["source-host"] = core.TargetTemplateLocalBare{}
	config.Targets["dest-host"] = core.TargetTemplateLocalBare{}
	config.Bundles[session.BundleID] = store.LocalBundle("/project")

	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	requireNoError(t, store.SaveState(&state))

	// S captured model-at-s, queued-at-s and effort-at-s while queued;
	// projection F later applied model-at-s, ran and completed queued-at-s,
	// and also accepted a post-capture prompt (post-s-move) that is NOT in the
	// mirror at S. effort-at-s is still outstanding at F.
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	modelAtS := core.RelayCommandSetConfig{Key: "model", Value: "opus"}
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "model-at-s", Command: modelAtS, CreatedAtMs: 90})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{
		CommandID:   "queued-at-s",
		Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("at-s")}},
		CreatedAtMs: 100,
	})
	effortAtS := core.RelayCommandSetConfig{Key: "effort", Value: "high"}
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "effort-at-s", Command: effortAtS, CreatedAtMs: 110})
	sOrdinal := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "model-at-s", StartedAtMs: 95})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{CommandID: "model-at-s", Outcome: core.RelayCommandOutcomeConfigured{}})
	loadedAtS, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	projection = *loadedAtS
	mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "queued-at-s", StartedAtMs: 150})
	mirrorCanonicalApply(t, &projection, core.RelayObservationCommandCompleted{
		CommandID: "queued-at-s",
		Outcome:   core.RelayCommandOutcomePrompt{StopReason: string(acpschema.StopReasonEndTurn)},
	})
	requireNoError(t, store.SaveMaterializedSession(&projection))
	postMoveCmd := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("post-s-move-body")}}
	loadedMoveProj, moveGen, err := store.LoadMaterializedSessionWithGeneration(id)
	requireNoError(t, err)
	postMoveEvent := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        loadedMoveProj.AppliedEventOrdinal + 1,
		PreviousDigest: loadedMoveProj.AppliedEventDigest,
		RecordedAtMs:   180,
		Observation: core.RelayObservationCommandQueued{
			CommandID:   "post-s-move",
			Command:     postMoveCmd,
			CreatedAtMs: 180,
		},
	}
	postMoveDigest, err := core.RelayEventDigest(&postMoveEvent)
	requireNoError(t, err)
	postMoveEvent.Digest = postMoveDigest
	projPostMove, err := transcript.ProjectRelayEvent(loadedMoveProj, &postMoveEvent)
	requireNoError(t, err)
	postMoveApply, err := store.ApplyProjectionEvent(id, moveGen, postMoveEvent.Ordinal, loadedMoveProj.AppliedEventDigest, postMoveEvent.Digest, &projPostMove.Mutation)
	requireNoError(t, err)
	if postMoveApply != core.ProjectionApplyOutcomeApplied {
		t.Fatalf("post-s-move apply outcome = %v, want Applied", postMoveApply)
	}
	requireNoError(t, transcript.ApplyCommittedProjectionEvent(&projection, &postMoveEvent, projPostMove.Mutation))

	rawPrompt, err := core.SerdeJSON(mirrorCanonicalText("at-s"))
	requireNoError(t, err)
	modelContent, err := transcript.QueuedCommandContent("model-at-s", modelAtS)
	requireNoError(t, err)
	effortContent, err := transcript.QueuedCommandContent("effort-at-s", effortAtS)
	requireNoError(t, err)
	// The configuration change settled after S, so no restore sends it again.
	sQueue := []core.CanonicalQueuedPrompt{{
		CommandID:  "model-at-s",
		Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindSetConfig, Key: modelAtS.Key, Value: modelAtS.Value},
		Content:    modelContent,
		QueuedAtMs: 90,
	}, {
		CommandID:  "queued-at-s",
		Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		Content:    []json.RawMessage{rawPrompt},
		QueuedAtMs: 100,
	}, {
		CommandID:  "effort-at-s",
		Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindSetConfig, Key: effortAtS.Key, Value: effortAtS.Value},
		Content:    effortContent,
		QueuedAtMs: 110,
	}}
	fields := core.SyncWorkerFields{
		Ordinal:       sOrdinal,
		QueuedPrompts: &sQueue,
		Mailbox: core.CheckpointMailboxRead{
			Mailbox:     core.CanonicalMailbox{},
			WakePrompts: map[string][]json.RawMessage{},
		},
	}
	files := MirrorGitParts(id, []string{"project"})
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	fieldsBytes, err := core.SerdeJSON(fields)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fixture-fields.json"), fieldsBytes, 0o666))
	files = slices.DeleteFunc(files, func(file checkpoint.ManifestFile) bool { return file.Path == "fields.json" })
	files = append(files, wholeFileManifestEntry("fields.json", "fixture-fields.json", fieldsBytes))
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		WorkerFieldsOrdinal: sOrdinal,
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitNotices:          []string{},
	}
	publishTestGeneration(t, id, 1, "one", mustMarshalManifest(t, &manifest))
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))

	destTarget := "dest-host"
	profile := "claude"
	operation := SourceRecoveryOperation(&session)
	operation.Phase = core.MovePhaseFailed
	operation.Selection = core.MoveSelection{
		SessionID:        id,
		ProfileID:        &profile,
		TargetTemplateID: &destTarget,
	}
	operation.QueueAdmissionStarted = false
	operation.QueueAdmissionFinished = false
	operation.Checkpoint = nil
	operation.SourceSnapshot = nil
	recovery := session
	operation.RecoverySession = &recovery
	requireNoError(t, store.SaveMoveOperation(&operation))

	controller := Controller{State: state, Config: config}
	// 1. Before QueueAdmissionStarted: moveConfirmation must present and hash
	// the exact lagging mirror queue (re-keyed off user:queued-at-s) rather
	// than SQLite's empty queue at F.
	first, err := controller.moveConfirmation(&operation.Selection, nil)
	requireNoError(t, err)
	confirmed := first.queued
	if first.active {
		t.Fatal("active = true, want false for captured retry")
	}
	wantID := core.MirrorReplayCommandID("queued-at-s")
	wantQueue := []string{wantID, "effort-at-s"}
	materializedIDs := func(queue []core.MaterializedQueuedPrompt) []string {
		ids := make([]string, 0, len(queue))
		for _, queued := range queue {
			ids = append(ids, queued.CommandID)
		}
		return ids
	}
	canonicalIDs := func(queue []core.CanonicalQueuedPrompt) []string {
		ids := make([]string, 0, len(queue))
		for _, queued := range queue {
			ids = append(ids, queued.CommandID)
		}
		return ids
	}
	if got := materializedIDs(confirmed); !slices.Equal(got, wantQueue) {
		t.Fatalf("confirmed queue = %v, want %v", got, wantQueue)
	}
	admittedQueue, err := controller.moveMirrorQueue(&operation)
	requireNoError(t, err)
	admitted := admittedQueue.queuedPrompts
	if got := canonicalIDs(admitted); !slices.Equal(got, wantQueue) {
		t.Fatalf("admitted queue = %v, want %v", got, wantQueue)
	}

	// 1b. During mirror-backed Move restore (preserveMoveQueue=true,
	// discardQueuedPrompts=true), restoreArchiveProjectionBody must replace
	// SQLite's queue with the mirror's captured queue (dropping post-s-move and
	// invalidating its pending acceptance receipt) so post-capture prompts do
	// not linger after the destination drains its real queue.
	moveCanonical, err := prepareMirrorCanonicalWithFields(id, fields, false)
	requireNoError(t, err)
	moveMirrorCut := struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}{V0: moveCanonical.SeedMailbox, V1: fields.Ordinal}
	requireNoError(t, restoreArchiveProjectionBody(context.Background(), id, &moveCanonical.Canonical, nil, checkpoint.QueueRestorePolicyDefer, true, &moveMirrorCut, mirrorProjectedResults{}))
	reloadedMove, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if got := materializedIDs(reloadedMove.QueuedPrompts); !slices.Equal(got, wantQueue) {
		t.Fatalf("Move projection queue after mirror restore = %v, want %v (without post-s-move)", got, wantQueue)
	}
	if postMoveState, err := store.ActorSubmissionCheckForCommand(id, nil, "post-s-move", postMoveCmd); err != nil || postMoveState.Command != (store.CommandSubmissionStatePending{}) {
		t.Fatalf("post-s-move receipt after Move mirror restore = %#v, %v; want Pending", postMoveState.Command, err)
	}

	// 2. Once QueueAdmissionStarted is true and the destination starts
	// queued-at-s-replay-1 and settles effort-at-s, a retry must keep the
	// confirmed queue rather than dropping effort-at-s, minting -replay-2 and
	// replaying the prompt a second time. The destination's settlement is
	// in the ledger the restore reads, so only the confirmation keeps it.
	operation.QueueAdmissionStarted = true
	operation.AcceptedPreparation = &core.MovePreparation{QueuedCommands: confirmed}
	requireNoError(t, store.SaveMoveOperation(&operation))
	mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
		CommandID:   wantID,
		Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("at-s")}},
		CreatedAtMs: 200,
	})
	mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: wantID, StartedAtMs: 200})
	requireNoError(t, store.SaveMaterializedSession(&projection))
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "effort-at-s", Command: effortAtS, CreatedAtMs: 210})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "effort-at-s", StartedAtMs: 211})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{CommandID: "effort-at-s", Outcome: core.RelayCommandOutcomeConfigured{}})

	retry, err := controller.moveConfirmation(&operation.Selection, nil)
	requireNoError(t, err)
	if got := materializedIDs(retry.queued); !slices.Equal(got, wantQueue) {
		t.Fatalf("retry confirmed queue = %v, want stable %v", got, wantQueue)
	}
	retryAdmittedQueue, err := controller.moveMirrorQueue(&operation)
	requireNoError(t, err)
	retryAdmitted := retryAdmittedQueue.queuedPrompts
	if got := canonicalIDs(retryAdmitted); !slices.Equal(got, wantQueue) || string(retryAdmitted[0].Content[0]) != string(rawPrompt) {
		t.Fatalf("retry admitted queue = %+v, want stable %v with the cut's content", retryAdmitted, wantQueue)
	}

	// 2b. Forward recovery of a legacy Move starts admission without a
	// confirmation. Discarding admits the cut's mail and no command; starting
	// work without confirmed IDs is refused rather than given new ones.
	legacy := operation
	legacy.AcceptedPreparation = nil
	legacy.Queue = core.ResumeQueueDispositionDiscard
	discardedQueue, err := controller.moveMirrorQueue(&legacy)
	requireNoError(t, err)
	discarded, discardedMail := discardedQueue.queuedPrompts, discardedQueue.mailbox
	if len(discarded) != 0 || discardedMail == nil || !mirrorMailboxEqual(*discardedMail, fields.Mailbox.Mailbox) {
		t.Fatalf("legacy discard admitted queue = %+v, mail = %+v; want no commands and the cut's mail", discarded, discardedMail)
	}
	legacy.Queue = core.ResumeQueueDispositionStart
	if started, err := controller.moveMirrorQueue(&legacy); err == nil {
		t.Fatalf("legacy start without a confirmation admitted %+v, want an error", started.queuedPrompts)
	}

	// 3. Explicit user discard on Resume (discardQueuedPrompts=true,
	// preserveMoveQueue=false) must PRESERVE acceptance receipts for prompts
	// accepted at or before the restore cut (so an API retry cannot re-execute
	// discarded work) while still dropping pending receipts strictly after cut.
	const idDiscard = "resume-explicit-discard-keeps-precut-receipt"
	sessionDiscard := store.CheckpointTestSession(idDiscard)
	stateDiscard := core.NewStateState()
	stateDiscard.Sessions.Insert(idDiscard, sessionDiscard)
	requireNoError(t, store.SaveState(&stateDiscard))

	projDiscard := core.MaterializedSessionEmpty(idDiscard)
	requireNoError(t, store.SaveMaterializedSession(&projDiscard))
	applyQueued := func(commandID string, cmd core.RelayCommandPrompt, recordedAtMs int64) uint64 {
		loaded, gen, err := store.LoadMaterializedSessionWithGeneration(idDiscard)
		requireNoError(t, err)
		event := core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        loaded.AppliedEventOrdinal + 1,
			PreviousDigest: loaded.AppliedEventDigest,
			RecordedAtMs:   recordedAtMs,
			Observation: core.RelayObservationCommandQueued{
				CommandID:   commandID,
				Command:     cmd,
				CreatedAtMs: recordedAtMs,
			},
		}
		digest, err := core.RelayEventDigest(&event)
		requireNoError(t, err)
		event.Digest = digest
		projected, err := transcript.ProjectRelayEvent(loaded, &event)
		requireNoError(t, err)
		outcome, err := store.ApplyProjectionEvent(idDiscard, gen, event.Ordinal, loaded.AppliedEventDigest, event.Digest, &projected.Mutation)
		requireNoError(t, err)
		if outcome != core.ProjectionApplyOutcomeApplied {
			t.Fatalf("%s apply outcome = %v, want Applied", commandID, outcome)
		}
		return event.Ordinal
	}
	preDiscardCmd := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("pre-cut-discarded")}}
	preCutOrdinal := applyQueued("pre-cut-discarded", preDiscardCmd, 100)
	postDiscardCmd := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("post-cut-lost")}}
	_ = applyQueued("post-cut-lost", postDiscardCmd, 200)
	loadedDiscard, err := store.LoadMaterializedSession(idDiscard)
	requireNoError(t, err)

	discardCanonical := core.CanonicalSessionSnapshot{
		EventFrontier:       loadedDiscard.AppliedEventOrdinal,
		EventFrontierDigest: loadedDiscard.AppliedEventDigest,
	}
	discardCut := struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}{V1: preCutOrdinal}
	requireNoError(t, restoreArchiveProjectionBody(context.Background(), idDiscard, &discardCanonical, nil, checkpoint.QueueRestorePolicyDiscard, false, &discardCut, mirrorProjectedResults{}))

	preState, err := store.ActorSubmissionCheckForCommand(idDiscard, nil, "pre-cut-discarded", preDiscardCmd)
	requireNoError(t, err)
	if _, accepted := preState.Command.(store.CommandSubmissionStateAccepted); !accepted {
		t.Fatalf("explicitly discarded pre-cut receipt = %#v, want Accepted", preState.Command)
	}
	postState, err := store.ActorSubmissionCheckForCommand(idDiscard, nil, "post-cut-lost", postDiscardCmd)
	requireNoError(t, err)
	if postState.Command != (store.CommandSubmissionStatePending{}) {
		t.Fatalf("post-cut lost prompt receipt = %#v, want Pending", postState.Command)
	}

	// Non-mirror checkpoint discard (mirrorMailbox == nil) also preserves the
	// receipt for an explicitly discarded prompt.
	preArchiveCmd := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("archive-discarded")}}
	_ = applyQueued("archive-discarded", preArchiveCmd, 300)
	loadedArchive, err := store.LoadMaterializedSession(idDiscard)
	requireNoError(t, err)
	archiveCanonical := core.CanonicalSessionSnapshot{
		EventFrontier:       loadedArchive.AppliedEventOrdinal,
		EventFrontierDigest: loadedArchive.AppliedEventDigest,
	}
	requireNoError(t, restoreArchiveProjectionBody(context.Background(), idDiscard, &archiveCanonical, nil, checkpoint.QueueRestorePolicyDiscard, false, nil, mirrorProjectedResults{}))
	archiveState, err := store.ActorSubmissionCheckForCommand(idDiscard, nil, "archive-discarded", preArchiveCmd)
	requireNoError(t, err)
	if _, accepted := archiveState.Command.(store.CommandSubmissionStateAccepted); !accepted {
		t.Fatalf("explicitly discarded non-mirror receipt = %#v, want Accepted", archiveState.Command)
	}
}

func TestMirrorCanonicalHostReplacement(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_REPLACEMENT_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const user = "user-prompt-1"
	const wake = "mailbox-wake-active123"
	const restart = "auto-continue-restart-1-user-prompt-1"
	for _, tc := range []struct {
		name, id, atCut, want string
		wantContext           bool
	}{
		{"active", user, user, restart, true},
		{"slash", user, user, restart, true},
		{"active-attachment", user, user, restart, true},
		{"wake", wake, wake, "auto-continue-restart-1-" + wake, true},
		{"reclaimed", restart, restart, "auto-continue-restart-2-" + user, true},
		{"steered", user, user, restart, true},
		{"legacy", user, "", restart, true},
		{"idle", "", "", "", false},
		{"autonomous", "", "", "", false},
		{"park", "park-question-123", "park-question-123", "", false},
		{"queued", user, "", "", true},
		{"late-wake", wake, "", "", true},
		{"late-user", user, "", "", true},
		{"late-slash", user, "", "", true},
		{"late-user-attachment", user, "", "", true},
		{"other-turn", user, "another-prompt", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "replacement-" + tc.name
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			projection := core.MaterializedSessionEmpty(id)
			queue := []core.CanonicalQueuedPrompt{}
			fields := core.SyncWorkerFields{QueuedPrompts: &queue}
			if tc.id != "" {
				var command core.RelayCommand = core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}}
				switch tc.name {
				case "slash", "late-slash":
					command = core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("/compact")}}
				case "active-attachment", "late-user-attachment":
					uri := (&core.AttachmentRef{Sha256: strings.Repeat("a", 64), MimeType: "image/png", Size: 4, Width: 1, Height: 1}).URI()
					command = core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
						mirrorCanonicalText("look"),
						{Kind: acpschema.ContentBlockKindImage, Image: &acpschema.ImageContent{MimeType: "image/png", URI: &uri}},
					}}
				}
				if tc.id == wake {
					command = core.RelayCommandMailboxWake{Events: []core.MailboxEvent{{Key: "mail", Source: "source", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyOperatorAway{Request: "away"}}}}
				}
				mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{CommandID: tc.id, Command: command, CreatedAtMs: 100})
				if tc.name == "queued" {
					cut, err := transcript.CanonicalSessionFromMaterializedOwned(projection)
					requireNoError(t, err)
					queue = cut.QueuedPrompts
					fields.Ordinal = projection.AppliedEventOrdinal
				}
				mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: tc.id, StartedAtMs: 100})
			} else if tc.name == "autonomous" {
				mirrorCanonicalApply(t, &projection, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100})
			}
			if tc.atCut != "" {
				fields.ActivePromptID = &tc.atCut
				fields.Ordinal = projection.AppliedEventOrdinal
			}
			switch tc.name {
			case "active":
				block := func(text string) []json.RawMessage {
					raw, err := json.Marshal(mirrorCanonicalText(text))
					requireNoError(t, err)
					return []json.RawMessage{raw}
				}
				fields.Mailbox.Mailbox = core.CanonicalMailbox{
					PromptContexts: map[string]string{user: "mail"},
					QuotaInput: core.CanonicalQuotaInput{
						FrozenPromptContexts: map[string]string{user: "frozen"},
						Claimed:              map[string][]json.RawMessage{user: block("claimed")},
						Steered:              map[string][]json.RawMessage{user: block("steered")},
					},
				}
			case "other-turn":
				fields.Ordinal = 0
			case "legacy":
				fields.QueuedPrompts = nil
			case "steered":
				projection.ActiveTurn.CommandID = "steering-command"
				projection.ActiveTurn.SteeredInto = &tc.id
			case "reclaimed":
				contextText := hostReplacementRecoveryContext
				fields.PendingPromptContext = &contextText
			case "wake":
				for _, item := range projection.Transcript {
					if item.StableID == "user:"+wake {
						t.Fatal("wake fixture contains user content")
					}
				}
			}
			requireNoError(t, store.SaveMaterializedSession(&projection))
			prepare := func(replacement bool) MirrorCanonical {
				t.Helper()
				result, err := prepareMirrorCanonicalWithFields(id, fields, replacement)
				requireNoError(t, err)
				requireNoError(t, result.Canonical.Validate())
				return result
			}
			if tc.name == "active" || tc.name == "legacy" {
				manual := prepare(false)
				if len(manual.Canonical.QueuedPrompts) != 0 || (manual.Canonical.PendingPromptContext != nil && strings.Contains(*manual.Canonical.PendingPromptContext, hostReplacementRecoveryContext)) {
					t.Fatal("manual restore continued interrupted work")
				}
			}
			result := prepare(true)
			canonical := &result.Canonical
			if result.ContinuationID != tc.want {
				t.Fatalf("continuation %q, want %q", result.ContinuationID, tc.want)
			}
			pending := canonical.PendingPromptContext
			if !tc.wantContext {
				if len(canonical.QueuedPrompts) != len(queue) || pending != nil {
					t.Fatalf("unexpected recovery %+v", canonical)
				}
				return
			}
			if pending == nil || !strings.HasPrefix(*pending, hostReplacementRecoveryContext) ||
				strings.Count(*pending, hostReplacementRecoveryContext) != 1 {
				t.Fatalf("missing or duplicated recovery context %+v", canonical)
			}
			if tc.want == "" {
				if len(canonical.QueuedPrompts) != len(queue) {
					t.Fatalf("unexpected queued prompts %+v", canonical.QueuedPrompts)
				}
				return
			}
			if len(canonical.QueuedPrompts) != 1 || canonical.QueuedPrompts[0].CommandID != tc.want {
				t.Fatalf("recovery queue %+v", canonical.QueuedPrompts)
			}
			content := canonical.QueuedPrompts[0].Content
			if len(content) != 1 || core.MaterializedContentText(content) != core.RestartRecoveryNote {
				t.Fatalf("content %s, want %q", content, core.RestartRecoveryNote)
			}
			// Every replacement continuation must accept PendingPromptContext so the Spot
			// recovery warning attaches to that turn (not deferred past a slash command).
			var firstBlock acpschema.ContentBlock
			requireNoError(t, json.Unmarshal(content[0], &firstBlock))
			if core.PromptIsSlashCommand([]acpschema.ContentBlock{firstBlock}) {
				t.Fatalf("replacement prompt still routes as a slash command")
			}
			retry := prepare(true)
			before, err := json.Marshal(canonical)
			requireNoError(t, err)
			after, err := json.Marshal(retry.Canonical)
			requireNoError(t, err)
			if string(before) != string(after) {
				t.Fatalf("retry differed: %s vs %s", before, after)
			}
			if tc.name == "active" {
				quota := result.SeedMailbox.QuotaInput.Pending
				if !strings.Contains(*pending, "mail") || !strings.Contains(*pending, "frozen") ||
					len(quota) != 2 || core.MaterializedContentText(quota[:1]) != "claimed" || core.MaterializedContentText(quota[1:]) != "steered" {
					t.Fatal("lost mailbox or quota context")
				}
				// Install projection preserving LastTurnOutcome, roll back on failed
				// resume, verify no continuation leaked, and verify a second host
				// replacement attempt still recognizes priorMirrorSettlement and queues
				// the identical continuation.
				materialized, err := transcript.MaterializedSessionFromCanonical(id, canonical)
				requireNoError(t, err)
				result.Results.applyTo(&materialized)
				requireNoError(t, store.SaveRestoredMaterializedSession(&materialized, false, &store.MirrorMailboxSeed{Mailbox: &result.SeedMailbox, Ordinal: fields.Ordinal}, nil))
				stripped := withoutHostReplacementContinuation(canonical, result.ContinuationID)
				requireNoError(t, stripped.Validate())
				restoreProjectionAfterFailedResumeWithResults(id, stripped, true, result.Results)
				restored, err := store.LoadMaterializedSession(id)
				requireNoError(t, err)
				if len(restored.QueuedPrompts) != 0 || len(canonical.QueuedPrompts) != 1 {
					t.Fatal("failed resume leaked recovery prompt or mutated archive")
				}
				if restored.LastTurnOutcome == nil || restored.LastTurnOutcome.CommandID != user {
					t.Fatalf("rollback lost settlement LastTurnOutcome: %+v", restored.LastTurnOutcome)
				}
				retryAfterRollback := prepare(true)
				if retryAfterRollback.ContinuationID != tc.want || len(retryAfterRollback.Canonical.QueuedPrompts) != 1 {
					t.Fatalf("retry after projection-install rollback lost continuation: %+v", retryAfterRollback)
				}
				// Fresh native session (!nativeContinuity) defers and replays the queue
				// because replacement leaves DiscardQueue=false (ReplayQueue=true).
				if got := restoreQueuePolicyBody(nil, false, true, true); got != checkpoint.QueueRestorePolicyDefer {
					t.Fatalf("fresh-native policy = %v, want Defer", got)
				}
				deferredSeed, err := checkpoint.RelaySeedForRestore(canonical, core.HarnessKindCodex, false, checkpoint.QueueRestorePolicyDefer)
				requireNoError(t, err)
				requireNoError(t, deferredSeed.Validate())
				if deferredSeed.PendingPromptContext == nil || !strings.Contains(*deferredSeed.PendingPromptContext, hostReplacementRecoveryContext) {
					t.Fatalf("deferred seed dropped recovery context: %+v", deferredSeed.PendingPromptContext)
				}
			}
			if tc.name == "wake" {
				seed, err := checkpoint.RelaySeedForRestore(canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
				requireNoError(t, err)
				requireNoError(t, seed.Validate())
				root := t.TempDir()
				data, err := json.Marshal(seed)
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(core.RestoredRelaySeedPath(root), data, 0600))
				relay, err := worker.DurableRelayOpen(root, id, "1.0.0")
				requireNoError(t, err)
				defer relay.Shutdown()
				baseline, err := relay.LiveSessionBaseline()
				requireNoError(t, err)
				if len(baseline.Queue) != 1 || baseline.Queue[0].CommandID != tc.want {
					t.Fatalf("baseline.Queue %+v", baseline.Queue)
				}
				blocks, ok := core.RelayCommandPromptBlocksForCommand(baseline.Queue[0].Command, baseline.Queue[0].CommandID)
				if !ok || len(blocks) != 1 || blocks[0].Text == nil || blocks[0].Text.Text != core.RestartRecoveryNote {
					t.Fatalf("wake restart blocks %+v", blocks)
				}
			}
		})
	}
}

// Hard-won: #2909: a prompt that never reached the agent was restored as
// interrupted and then sent again under a mirror replay ID.
func TestMirrorCanonicalReturnsUnsentTurnToQueue(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_UNSENT_TURN_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const earlier, prompt = "prompt-earlier", "prompt-first"
	rawWork, err := core.SerdeJSON(mirrorCanonicalText("work"))
	requireNoError(t, err)
	selected := func(id string) (selections, unfinished int) {
		t.Helper()
		database, err := store.OpenConnectionReadOnly(store.DatabasePath())
		requireNoError(t, err)
		defer database.Close()
		requireNoError(t, database.QueryRow(`SELECT
            (SELECT COUNT(*) FROM session_turn_selections WHERE session_id=?1 AND command_id=?2),
            (SELECT COUNT(*) FROM session_unfinished_turns WHERE session_id=?1 AND command_id=?2)`, id, prompt).Scan(&selections, &unfinished))
		return selections, unfinished
	}
	for _, tc := range []struct {
		name string
		// startedAfterCut starts the prompt after the capture, as a live
		// worker does with a prompt queued at the cut.
		startedAfterCut bool
		// replied has the agent answer before the target is lost.
		replied bool
		// activeAtCut is the capture of an older or live worker, which
		// may have sent the prompt.
		activeAtCut bool
		// hostReplacement restores onto a replacement Spot host.
		hostReplacement bool
		returned        bool
	}{
		{name: "pending-at-cut", returned: true},
		{name: "pending-host-replacement", hostReplacement: true, returned: true},
		// A live worker reads its queue before it collects the native
		// session, so a prompt started after the cut may be in it.
		{name: "queued-at-cut", startedAfterCut: true},
		{name: "replied-after-cut", startedAfterCut: true, replied: true},
		{name: "active-at-cut", activeAtCut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "unsent-" + tc.name
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			empty := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&empty))
			mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{
				CommandID: earlier, CreatedAtMs: 90,
				Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("earlier")}},
			})
			mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: earlier, StartedAtMs: 91})
			mirrorCanonicalProject(t, id, core.RelayObservationCommandCompleted{CommandID: earlier, Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn"}})
			accepted := mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{
				CommandID: prompt, CreatedAtMs: 100,
				Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("work")}},
			})
			cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: prompt, StartedAtMs: 101})
			if tc.startedAfterCut {
				cut = accepted
			}
			if tc.replied {
				mirrorCanonicalProject(t, id, core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
					Kind:              acpschema.SessionUpdateKindAgentMessageChunk,
					AgentMessageChunk: &acpschema.ContentChunk{Content: mirrorCanonicalText("lost reply")},
				}})
			}
			if selections, unfinished := selected(id); selections != 1 || unfinished != 1 {
				t.Fatalf("start recorded %d selections, %d unfinished", selections, unfinished)
			}
			// The capture's assessment context holds the prompt's first
			// start, as every capture taken while it was started does.
			context := core.DefaultContextHistory()
			context.User(earlier, []acpschema.ContentBlock{mirrorCanonicalText("earlier")})
			context.User(prompt, []acpschema.ContentBlock{mirrorCanonicalText("work")})
			assessment, err := core.SerdeJSON(core.Checkpoint{Version: 1, Context: &context})
			requireNoError(t, err)
			assessmentUsers := func(state json.RawMessage) []string {
				t.Helper()
				decoded, err := core.CheckpointDecode(state)
				requireNoError(t, err)
				var ids []string
				for _, message := range decoded.Context.Messages {
					ids = append(ids, message.ID)
				}
				return ids
			}
			queue := []core.CanonicalQueuedPrompt{}
			fields := core.SyncWorkerFields{Ordinal: cut, QueuedPrompts: &queue, AssessmentState: assessment}
			if tc.activeAtCut {
				active := prompt
				fields.ActivePromptID = &active
			} else {
				queue = append(queue, core.CanonicalQueuedPrompt{
					CommandID: prompt, QueuedAtMs: 100,
					Kind:    core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
					Content: []json.RawMessage{rawWork},
				})
			}
			// A Move confirms the queue before the restore settles the cut.
			preview, err := loadMirrorCut(id, &fields)
			requireNoError(t, err)
			previewQueue := preview.restoredQueue(&fields, &core.CanonicalMailbox{})
			first, err := prepareMirrorCanonicalWithFields(id, fields, tc.hostReplacement)
			requireNoError(t, err)
			requireNoError(t, first.Canonical.Validate())
			if !slices.EqualFunc(previewQueue, first.Canonical.QueuedPrompts, func(a, b core.CanonicalQueuedPrompt) bool { return a.CommandID == b.CommandID }) {
				t.Fatalf("Move preview %+v differs from the restored queue %+v", previewQueue, first.Canonical.QueuedPrompts)
			}
			settled, _, err := store.LoadMaterializedSessionWithGeneration(id)
			requireNoError(t, err)
			// A retry finds the settlement and writes nothing more.
			retry, err := prepareMirrorCanonicalWithFields(id, fields, tc.hostReplacement)
			requireNoError(t, err)
			again, _, err := store.LoadMaterializedSessionWithGeneration(id)
			requireNoError(t, err)
			if again.AppliedEventOrdinal != settled.AppliedEventOrdinal || !reflect.DeepEqual(retry.Canonical.QueuedPrompts, first.Canonical.QueuedPrompts) {
				t.Fatalf("retry moved the frontier %d -> %d or changed the queue %+v -> %+v",
					settled.AppliedEventOrdinal, again.AppliedEventOrdinal, first.Canonical.QueuedPrompts, retry.Canonical.QueuedPrompts)
			}
			interrupted := slices.ContainsFunc(settled.Transcript, func(item *core.TranscriptItem) bool {
				return strings.HasPrefix(item.StableID, core.WorkInterruptedItemPrefix)
			})
			got := first.Canonical.QueuedPrompts
			if !tc.returned {
				if !interrupted || !first.SettledInterruptedTurn || settled.ActiveTurn != nil {
					t.Fatalf("a prompt that may have reached the agent must settle as interrupted: interrupted=%v settled=%v active=%+v",
						interrupted, first.SettledInterruptedTurn, settled.ActiveTurn)
				}
				if tc.activeAtCut && len(got) != 0 {
					t.Fatalf("a prompt active at the cut must not be sent again: %+v", got)
				}
				if selections, _ := selected(id); selections != 1 {
					t.Fatalf("a lost turn keeps its selection: %d selections", selections)
				}
				return
			}
			if interrupted || first.SettledInterruptedTurn || settled.ActiveTurn != nil {
				t.Fatalf("unsent prompt was settled as interrupted: interrupted=%v settled=%v active=%+v",
					interrupted, first.SettledInterruptedTurn, settled.ActiveTurn)
			}
			if _, idle := settled.Execution.(core.MaterializedExecutionStateIdle); !idle {
				t.Fatalf("execution = %#v", settled.Execution)
			}
			if outcome := settled.LastTurnOutcome; outcome == nil || outcome.CommandID != earlier {
				t.Fatalf("last turn outcome = %+v", outcome)
			}
			if len(got) != 1 || got[0].CommandID != prompt || !reflect.DeepEqual(got[0].Content, queue[0].Content) {
				t.Fatalf("restored queue = %+v", got)
			}
			if q := settled.QueuedPrompts; len(q) != 1 || q[0].CommandID != prompt || q[0].QueuedAtMs != 100 ||
				q[0].AcceptedOrdinal == nil || *q[0].AcceptedOrdinal != accepted {
				t.Fatalf("projection queue = %+v", q)
			}
			if selections, unfinished := selected(id); selections != 0 || unfinished != 0 {
				t.Fatalf("requeued prompt kept %d selections, %d unfinished", selections, unfinished)
			}
			for _, restored := range []MirrorCanonical{first, retry} {
				// The restored start records the prompt again.
				if users := assessmentUsers(restored.Canonical.AssessmentState); !slices.Equal(users, []string{"user:" + earlier}) {
					t.Fatalf("restored assessment context = %v", users)
				}
				notice := restored.Canonical.PendingPromptContext
				if noticed := notice != nil && strings.Contains(*notice, hostReplacementRecoveryContext); noticed != tc.hostReplacement || restored.ContinuationID != "" {
					t.Fatalf("host replacement %v: context = %v, continuation = %q", tc.hostReplacement, notice, restored.ContinuationID)
				}
			}
			// The restored worker starts the prompt under its own ID, and
			// the conversation shows it once.
			requireNoError(t, store.ReplaceMaterializedQueuedPrompts(id, transcript.MaterializedQueuedPromptsFromCanonical(got)))
			mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: prompt, StartedAtMs: 200})
			mirrorCanonicalProject(t, id, core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
				Kind:              acpschema.SessionUpdateKindAgentMessageChunk,
				AgentMessageChunk: &acpschema.ContentChunk{Content: mirrorCanonicalText("reply")},
			}})
			resumed, _, err := store.LoadMaterializedSessionWithGeneration(id)
			requireNoError(t, err)
			users := 0
			for _, item := range resumed.Transcript {
				if item.StableID == "user:"+prompt {
					users++
				}
			}
			if users != 1 || resumed.ActiveTurn == nil || resumed.ActiveTurn.CommandID != prompt {
				t.Fatalf("resumed transcript = %+v active = %+v", resumed.Transcript, resumed.ActiveTurn)
			}
			if selections, unfinished := selected(id); selections != 1 || unfinished != 1 {
				t.Fatalf("restored start recorded %d selections, %d unfinished", selections, unfinished)
			}
		})
	}
}
