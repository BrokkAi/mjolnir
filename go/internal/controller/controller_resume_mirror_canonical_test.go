// Port of the `#[cfg(test)]` items of
// mj-controller/src/controller/resume/mirror_canonical.rs.

package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// The caller holds the session sync slot and lifecycle admission throughout restore.
func prepareMirrorCanonical(sessionID string, sessionDir string, manifest *checkpoint.Manifest) (MirrorCanonical, error) {
	fields, err := readMirrorWorkerFields(sessionDir, manifest)
	if err != nil {
		return MirrorCanonical{}, err
	}
	return prepareMirrorCanonicalWithFields(sessionID, fields)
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
		mailbox := core.CanonicalMailbox{DeliveredEventKeys: map[string]uint64{"delivered": 1}}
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

		result, err := prepareMirrorCanonicalWithFields(id, fields)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, true, checkpoint.QueueRestorePolicyRestore)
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
		wantCtx := "active-frozen\n\nexisting pending context"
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
		retry, err := prepareMirrorCanonicalWithFields(id, fields)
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

		result, err := prepareMirrorCanonicalWithFields(id, fields)
		requireNoError(t, err)
		requireNoError(t, result.Canonical.Validate())
		if result.Canonical.Mailbox == nil || len(result.Canonical.Mailbox.PromptContexts) != 0 || len(result.Canonical.Mailbox.QuotaInput.Steered) != 0 {
			t.Fatalf("steered active turn left stale contexts: %+v", result.Canonical.Mailbox)
		}
		if len(result.Canonical.Mailbox.QuotaInput.Pending) != 1 || string(result.Canonical.Mailbox.QuotaInput.Pending[0]) != string(rawBlock("steered-block")) {
			t.Fatalf("steered block not retained in Pending: %s", result.Canonical.Mailbox.QuotaInput.Pending)
		}

		retry, err := prepareMirrorCanonicalWithFields(id, fields)
		requireNoError(t, err)
		requireNoError(t, retry.Canonical.Validate())
		if !mirrorMailboxEqual(retry.SeedMailbox, result.SeedMailbox) {
			t.Fatalf("steered retry SeedMailbox mismatch")
		}
	}

	// Case 3: S = F + 1 (worker ahead by exactly the ordinal restore assigns
	// to its synthetic CommandInterrupted): notification and native-use
	// metadata at F+1 must be clamped against original prefix F (never
	// admitted by the synthetic frontier F+1), and input held by an unseen
	// worker-ahead active prompt must be preserved across first run and retry.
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
						"prompt-ahead":  "mail",
						"prompt-unseen": "unseen-mail",
					},
					QuotaInput: core.CanonicalQuotaInput{
						Pending: []json.RawMessage{rawBlock("prior-pending")},
						Claimed: map[string][]json.RawMessage{
							"prompt-unseen": {rawBlock("unseen-claimed")},
						},
						Steered: map[string][]json.RawMessage{
							"prompt-unseen": {rawBlock("unseen-steered")},
						},
						FrozenPromptContexts: map[string]string{
							"prompt-unseen": "unseen-frozen",
						},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
			PendingPromptContext: &existingPending,
		}

		for attempt := 0; attempt < 2; attempt++ {
			result, err := prepareMirrorCanonicalWithFields(id, fields)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			seed, err := checkpoint.RelaySeedForRestore(&result.Canonical, true, checkpoint.QueueRestorePolicyRestore)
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
				t.Fatalf("attempt %d: expected mailbox with preserved worker-ahead quota input", attempt)
			}
			mb := result.Canonical.Mailbox
			if len(mb.PromptContexts) != 0 || len(mb.QuotaInput.Claimed) != 0 || len(mb.QuotaInput.Steered) != 0 || len(mb.QuotaInput.FrozenPromptContexts) != 0 {
				t.Fatalf("attempt %d: expected all non-queued command maps pruned, got %+v", attempt, mb)
			}
			wantPending := []json.RawMessage{rawBlock("unseen-claimed"), rawBlock("unseen-steered"), rawBlock("prior-pending")}
			if len(mb.QuotaInput.Pending) != len(wantPending) {
				t.Fatalf("attempt %d: Pending len = %d, want %d: %s", attempt, len(mb.QuotaInput.Pending), len(wantPending), mb.QuotaInput.Pending)
			}
			for i := range wantPending {
				if string(mb.QuotaInput.Pending[i]) != string(wantPending[i]) {
					t.Fatalf("attempt %d: Pending[%d] = %s, want %s", attempt, i, mb.QuotaInput.Pending[i], wantPending[i])
				}
			}
			wantCtx := "unseen-frozen\n\nbase-pending-context"
			if result.Canonical.PendingPromptContext == nil || *result.Canonical.PendingPromptContext != wantCtx {
				t.Fatalf("attempt %d: PendingPromptContext = %v, want %q", attempt, result.Canonical.PendingPromptContext, wantCtx)
			}
		}
	}

	// Case 4: S < F (lagging mirror captured while a prompt held quota/steered/
	// frozen input, then projection recorded that prompt being interrupted
	// without a continuation before target loss): the carried input is preserved
	// into Pending and PendingPromptContext instead of dropped.
	{
		const id = "worker-behind-interrupted-quota"
		session := store.CheckpointTestSession(id)
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		requireNoError(t, store.SaveState(&state))

		projection := core.MaterializedSessionEmpty(id)
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "prompt-quota",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("retry")}},
			CreatedAtMs: 100,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-quota", StartedAtMs: 100})
		snapshotOrdinal := projection.AppliedEventOrdinal
		reason := core.OutcomeReasonWorkerRestarted
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandInterrupted{
			CommandID: "prompt-quota",
			Command:   core.RelayCommandKindPrompt,
			Message:   "bridge exited",
			Reason:    &reason,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandQueued{
			CommandID:   "prompt-next",
			Command:     core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{mirrorCanonicalText("next")}},
			CreatedAtMs: 200,
		})
		mirrorCanonicalApply(t, &projection, core.RelayObservationCommandStarted{CommandID: "prompt-next", StartedAtMs: 200})
		requireNoError(t, store.SaveMaterializedSession(&projection))

		fields := core.SyncWorkerFields{
			Ordinal: snapshotOrdinal,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox: core.CanonicalMailbox{
					PromptContexts: map[string]string{"prompt-quota": "old-mail"},
					QuotaInput: core.CanonicalQuotaInput{
						Claimed:              map[string][]json.RawMessage{"prompt-quota": {rawBlock("quota-claimed")}},
						Steered:              map[string][]json.RawMessage{"prompt-quota": {rawBlock("quota-steered")}},
						FrozenPromptContexts: map[string]string{"prompt-quota": "quota-frozen"},
					},
				},
				WakePrompts: map[string][]json.RawMessage{},
			},
		}

		for attempt := 0; attempt < 2; attempt++ {
			result, err := prepareMirrorCanonicalWithFields(id, fields)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			if !result.EvidenceDowngraded {
				t.Fatalf("attempt %d: expected EvidenceDowngraded=true for S < F", attempt)
			}
			if result.Canonical.Mailbox == nil || len(result.Canonical.Mailbox.QuotaInput.Pending) != 2 {
				t.Fatalf("attempt %d: lagging mirror QuotaInput.Pending = %+v, want 2 retained blocks", attempt, result.Canonical.Mailbox)
			}
			if string(result.Canonical.Mailbox.QuotaInput.Pending[0]) != string(rawBlock("quota-claimed")) ||
				string(result.Canonical.Mailbox.QuotaInput.Pending[1]) != string(rawBlock("quota-steered")) {
				t.Fatalf("attempt %d: lagging mirror QuotaInput.Pending = %s", attempt, result.Canonical.Mailbox.QuotaInput.Pending)
			}
			if result.Canonical.PendingPromptContext == nil || *result.Canonical.PendingPromptContext != "quota-frozen" {
				t.Fatalf("attempt %d: lagging mirror PendingPromptContext = %v, want %q", attempt, result.Canonical.PendingPromptContext, "quota-frozen")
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
			result, err := prepareMirrorCanonicalWithFields(tc.id, fields)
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
				result, err := prepareMirrorCanonicalWithFields(id, fields)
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
				result, err := prepareMirrorCanonicalWithFields(id, fields)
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
