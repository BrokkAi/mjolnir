package controller

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestSecondParentRepair(t *testing.T) {
	if !resumeOriginTestsInChild(t, "MJ_TEST_SECOND_PARENT_REPAIR") {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, t.TempDir(), sessionID)
	requireNoError(t, store.SaveSession(&session))
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP4z8DwHwAFgAI/yZmaPdoAAAAASUVORK5CYII="
	data, err := base64.StdEncoding.DecodeString(png)
	requireNoError(t, err)
	ref, err := core.NewAttachmentRef(data, "image/png", 1, 1)
	requireNoError(t, err)
	block, err := json.Marshal(ref.ContentBlock())
	requireNoError(t, err)
	original := []json.RawMessage{json.RawMessage(`{"type":"text","text":"inspect this"}`), block}
	prior := resumeOriginClaudePriorSnapshot()
	prepared := core.CanonicalQueuedPrompt{CommandID: core.RestartContinuationID("original"), Content: original}
	_, _, err = prepareParentRestart(&prepared, &prior)
	requireNoError(t, err)
	saved := []core.CanonicalQueuedPrompt{prepared, {CommandID: "stale", Content: original}}
	next := core.RestartContinuationID(prepared.CommandID)
	older := core.CanonicalQueuedPrompt{CommandID: prepared.CommandID, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"older task"}`)}}
	_, _, err = prepareParentRestart(&older, &prior)
	requireNoError(t, err)
	exact := prepared
	exact.CommandID = next
	both := []core.CanonicalQueuedPrompt{older, exact}
	wake := core.RestartContinuationID(core.GeneratedPromptMailboxWake.CommandID("01234567"))
	nextWake := core.RestartContinuationID(wake)
	savedWake := prepared
	savedWake.CommandID = wake
	for _, tc := range []struct {
		name, id string
		content  []json.RawMessage
		copy     parentRecoveryCopy
		ordinary bool
	}{
		{"projection", prepared.CommandID, prepared.Content, parentRecoveryCopy{}, false},
		{"archive", prepared.CommandID, original, parentRecoveryCopy{archived: &core.CanonicalSessionSnapshot{QueuedPrompts: saved}}, false},
		{"mirror", prepared.CommandID, nil, parentRecoveryCopy{fields: &core.SyncWorkerFields{QueuedPrompts: &saved}}, false},
		{"archive note only", next, prepared.Content[2:], parentRecoveryCopy{archived: &core.CanonicalSessionSnapshot{QueuedPrompts: saved}}, false},
		{"mirror note only", next, prepared.Content[2:], parentRecoveryCopy{fields: &core.SyncWorkerFields{QueuedPrompts: &saved}}, false},
		{"archive after restart", next, nil, parentRecoveryCopy{archived: &core.CanonicalSessionSnapshot{QueuedPrompts: saved}}, false},
		{"mirror after restart", next, nil, parentRecoveryCopy{fields: &core.SyncWorkerFields{QueuedPrompts: &saved}}, false},
		{"exact before ancestor", next, nil, parentRecoveryCopy{archived: &core.CanonicalSessionSnapshot{QueuedPrompts: both}}, false},
		{"wake", wake, nil, parentRecoveryCopy{fields: &core.SyncWorkerFields{Mailbox: core.CheckpointMailboxRead{WakePrompts: map[string][]json.RawMessage{wake: prepared.Content}}}}, false},
		{"archive next wake", nextWake, nil, parentRecoveryCopy{archived: &core.CanonicalSessionSnapshot{QueuedPrompts: []core.CanonicalQueuedPrompt{savedWake}}}, false},
		{"mirror next wake", nextWake, nil, parentRecoveryCopy{fields: &core.SyncWorkerFields{Mailbox: core.CheckpointMailboxRead{WakePrompts: map[string][]json.RawMessage{wake: prepared.Content}}}}, false},
		{"ordinary", prepared.CommandID, original, parentRecoveryCopy{}, true},
		{"middle text", prepared.CommandID, []json.RawMessage{prepared.Content[0], original[0], prepared.Content[2]}, parentRecoveryCopy{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := tc.id
			content := tc.content
			if tc.id == next && content == nil {
				initial, content = prepared.CommandID, prepared.Content
			}
			prior.QueuedPrompts = []core.CanonicalQueuedPrompt{{CommandID: initial, Content: content, QueuedAtMs: 1}}
			projection, err := transcript.MaterializedSessionFromCanonical(sessionID, &prior)
			requireNoError(t, err)
			if initial != tc.id {
				reason := core.OutcomeReasonWorkerRestarted
				for _, observation := range []core.RelayObservation{
					core.RelayObservationCommandStarted{CommandID: initial, StartedAtMs: 2},
					core.RelayObservationCommandInterrupted{CommandID: initial, Command: core.RelayCommandKindPrompt, Reason: &reason, ContinuationID: &next, Message: "worker restarted"},
				} {
					event := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: projection.AppliedEventOrdinal + 1, PreviousDigest: projection.AppliedEventDigest, Observation: observation}
					event.RecordedAtMs = int64(event.Ordinal) * 100
					event.Digest, err = core.RelayEventDigest(&event)
					requireNoError(t, err)
					projected, err := transcript.ProjectRelayEvent(&projection, &event)
					requireNoError(t, err)
					requireNoError(t, transcript.ApplyCommittedProjectionEvent(&projection, &event, projected.Mutation))
				}
				queue := projection.QueuedPrompts
				if len(queue) != 1 || queue[0].CommandID != next || len(queue[0].Content) != 0 {
					t.Fatalf("requeued %+v", queue)
				}
			}
			requireNoError(t, store.SaveMaterializedSession(&projection))
			recovered, lost, err := currentParentProjection(sessionID, tc.copy, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			seed, err := checkpoint.RelaySeedForRestore(&recovered, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			if len(lost) != 0 || len(seed.QueuedPrompts) != 1 || seed.PendingPromptContext != nil || seed.QueuedPrompts[0].PreparedRestart == tc.ordinary {
				t.Fatalf("seed %+v, lost %v", seed, lost)
			}
			root := t.TempDir()
			attachments := core.AttachmentStoreWorker(root)
			requireNoError(t, attachments.Install(&ref, data))
			raw, err := json.Marshal(seed)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(core.RestoredRelaySeedPath(root), raw, 0600))
			relay, err := worker.DurableRelayOpenForHarness(root, sessionID, "1.0.0", core.HarnessKindCodex, nil)
			requireNoError(t, err)
			defer relay.Shutdown()
			_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{})
			requireNoError(t, err)
			claimed, err := relay.ClaimPendingCommands(true)
			requireNoError(t, err)
			if len(claimed) != 1 || claimed[0].CommandID != tc.id {
				t.Fatalf("claimed %+v", claimed)
			}
			prompt, err := worker.StandInDispatchedPrompt(root, claimed[0])
			requireNoError(t, err)
			if !tc.ordinary {
				if len(prompt) != 3 || prompt[0].Resource == nil || !strings.Contains(prompt[0].Resource.Resource.TextResourceContents.Text, "inspect this") || prompt[1].Image == nil || prompt[1].Image.Data != png {
					t.Fatalf("dispatch %+v", prompt)
				}
				prompt = prompt[2:]
			}
			if len(prompt) != 1 || prompt[0].Text == nil || prompt[0].Text.Text != core.RestartRecoveryNote {
				t.Fatalf("note %+v", prompt)
			}
			if tc.name == "projection" {
				fresh, _, err := currentParentProjection(sessionID, tc.copy, parentRestartHandoff, checkpoint.QueueRestorePolicyRestore)
				requireNoError(t, err)
				if !fresh.QueuedPrompts[0].PreparedRestart {
					t.Fatal("fresh repair lost the prepared marker")
				}
				seed, err = checkpoint.RelaySeedForRestore(&fresh, core.HarnessKindCodex, false, checkpoint.QueueRestorePolicyRestore)
				requireNoError(t, err)
				_, err = seedParentRestarts(&seed, &fresh, 8192, nil)
				requireNoError(t, err)
				if seed.PendingPromptContext == nil || !strings.Contains(*seed.PendingPromptContext, "work") {
					t.Fatal("fresh repair omitted history")
				}
			}
		})
	}
}
