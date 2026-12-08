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

// mirrorMailboxEqual is the `==` of Rust's `CanonicalMailbox`: maps and
// vectors compare by content, whether empty or absent.
func mirrorMailboxEqual(left, right core.CanonicalMailbox) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}
