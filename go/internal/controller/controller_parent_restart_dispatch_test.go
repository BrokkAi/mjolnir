package controller

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestParentRestartDispatch(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP4z8DwHwAFgAI/yZmaPdoAAAAASUVORK5CYII="
	image, err := base64.StdEncoding.DecodeString(png)
	requireNoError(t, err)
	ref, err := core.NewAttachmentRef(image, "image/png", 1, 1)
	requireNoError(t, err)
	file := []byte("please review the parser")
	link, err := core.NewFileAttachmentRef(file, "task.txt", "text/plain")
	requireNoError(t, err)
	source := core.AttachmentStoreWorker(t.TempDir())
	requireNoError(t, source.Install(&ref, image))
	requireNoError(t, source.InstallFile(&link, file))
	artifacts, err := source.ArchiveArtifacts()
	requireNoError(t, err)
	imageBlock, err := json.Marshal(ref.ContentBlock())
	requireNoError(t, err)
	fileBlock, err := json.Marshal(link.ContentBlock())
	requireNoError(t, err)
	note, err := restartNoteBlock()
	requireNoError(t, err)
	slash := []json.RawMessage{json.RawMessage(`{"type":"text","text":"/review"}`)}
	task := json.RawMessage(`{"type":"text","text":"inspect this"}`)
	restartID := core.RestartContinuationID("original")
	earlier := json.RawMessage(`{"type":"text","text":"earlier quota input"}`)
	claimedText := core.CanonicalQuotaInput{Claimed: map[string][]json.RawMessage{restartID: {earlier}}}
	taskMedia := []json.RawMessage{task, imageBlock, fileBlock}
	media := []json.RawMessage{earlier, imageBlock, fileBlock}
	for _, tc := range []struct {
		name                   string
		input                  []json.RawMessage
		fromHistory, wantSlash bool
		drop, wantText         string
		quota                  core.CanonicalQuotaInput
		wantImages, wantFiles  int
	}{
		{name: "queued slash", input: slash, wantSlash: true},
		{name: "slash in history", input: slash, fromHistory: true, wantText: "/review"},
		{name: "text", input: []json.RawMessage{task}, wantText: "inspect this"},
		{name: "text and image", input: []json.RawMessage{task, imageBlock}, wantText: "inspect this", wantImages: 1},
		{name: "file alone in history", input: []json.RawMessage{fileBlock}, fromHistory: true, wantFiles: 1},
		{name: "remove", drop: "remove", input: taskMedia, quota: claimedText},
		{name: "cancel", drop: "cancel", input: taskMedia, quota: claimedText},
		{name: "discard", drop: "discard", input: taskMedia, quota: claimedText},
		{name: "discard task media without debt", drop: "discard", input: taskMedia},
		{name: "pending media without queue", drop: "empty", quota: core.CanonicalQuotaInput{Pending: media}, wantImages: 1, wantFiles: 1},
		{name: "remove with steered media", drop: "remove", input: []json.RawMessage{task}, quota: core.CanonicalQuotaInput{Steered: map[string][]json.RawMessage{restartID: media}}, wantImages: 1, wantFiles: 1},
		{name: "discard with claimed and steered media", drop: "discard", input: []json.RawMessage{task}, quota: core.CanonicalQuotaInput{
			Claimed: map[string][]json.RawMessage{restartID: {earlier, imageBlock}},
			Steered: map[string][]json.RawMessage{restartID: {fileBlock}},
		}, wantImages: 1, wantFiles: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := resumeOriginClaudePriorSnapshot()
			prior.Transcript[0].Body = core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"shared prior turn"}`)}}
			id := restartID
			q := core.CanonicalQueuedPrompt{CommandID: id, Content: tc.input}
			if tc.fromHistory || tc.wantSlash {
				prior.Transcript[0].StableID = "user:original"
				prior.Transcript[0].Body = core.CanonicalTranscriptBodyUser{Content: tc.input}
			}
			if tc.fromHistory {
				q.Content = []json.RawMessage{note}
			}
			if tc.drop != "" && tc.drop != "empty" {
				interrupted := prior.Transcript[0]
				interrupted.StableID = "user:original"
				interrupted.Position = prior.Transcript[len(prior.Transcript)-1].Position + 1
				interrupted.Body = core.CanonicalTranscriptBodyUser{Content: tc.input}
				prior.Transcript = append(prior.Transcript, interrupted)
				if tc.drop == "cancel" {
					q.Content = []json.RawMessage{note}
				}
			}
			if tc.drop != "empty" {
				prior.QueuedPrompts = []core.CanonicalQueuedPrompt{q}
			}
			capture := parentRecoveryCopy{fields: &core.SyncWorkerFields{
				Ordinal: prior.EventFrontier,
				Mailbox: core.CheckpointMailboxRead{Mailbox: core.CanonicalMailbox{QuotaInput: tc.quota}},
			}}
			capture.restoreProjectedMailbox(&prior, parentRestartHandoff)
			seed, err := checkpoint.RelaySeedForRestore(&prior, core.HarnessKindCodex, false, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			missing, err := seedParentRestarts(&seed, &prior, 8192)
			requireNoError(t, err)
			if len(missing) != 0 {
				t.Fatalf("reported missing input for %v", missing)
			}
			before, err := json.Marshal(seed)
			requireNoError(t, err)
			missing, err = seedParentRestarts(&seed, &prior, 8192)
			requireNoError(t, err)
			after, err := json.Marshal(seed)
			requireNoError(t, err)
			if len(missing) != 0 || string(before) != string(after) {
				t.Fatalf("second preparation reported missing %v or changed seed from %s to %s", missing, before, after)
			}
			if tc.drop == "discard" {
				prior.QueuedPrompts, prior.Mailbox, prior.PendingPromptContext = seed.QueuedPrompts, seed.Mailbox, seed.PendingPromptContext
				seed, err = checkpoint.RelaySeedForRestore(&prior, core.HarnessKindCodex, false, checkpoint.QueueRestorePolicyDiscard)
				requireNoError(t, err)
			}
			if tc.drop == "discard" && tc.wantImages > 0 {
				if len(seed.QueuedPrompts) != 0 || seed.Mailbox == nil || !reflect.DeepEqual(seed.Mailbox.QuotaInput.Pending, media) {
					t.Fatal("discard did not move quota attachments to pending input")
				}
			}
			archive := CheckpointArchiveInput(strings.Repeat("a", 32), prior.EventFrontier, nil, artifacts)
			archive.CanonicalSession.Transcript = prior.Transcript
			archivePath := filepath.Join(t.TempDir(), "parent.hel.zip")
			wantPath := ""
			if tc.wantImages+tc.wantFiles > 0 || tc.drop == "remove" || tc.drop == "cancel" {
				wantPath = archivePath
			}
			recovery := parentRecoveryCopy{openArchive: func([]parentAttachmentGroup) (verifiedResumeArchive, error) {
				if wantPath == "" {
					t.Fatal("opened archive without surviving attachments")
				}
				_, err := checkpoint.WriteArchiveAtomic(archivePath, &archive)
				return verifiedResumeArchive{ArchivePath: archivePath}, err
			}}
			path, err := recovery.attachmentArchive(&seed)
			requireNoError(t, err)
			if path != wantPath {
				t.Fatalf("selected archive %q, want %q", path, wantPath)
			}
			spec := checkpoint.CheckpointRestoreSpec{
				ArchivePath:        path,
				WorkspaceRoot:      t.TempDir(),
				RelayRoot:          t.TempDir(),
				RestoreAttachments: path != "",
				QueuePolicy:        checkpoint.QueueRestorePolicyRestore,
			}
			_, err = checkpoint.RestoreMissingParentCheckpoint(&spec, nil, &seed)
			requireNoError(t, err)
			relay, err := worker.DurableRelayOpenForHarness(spec.RelayRoot, archive.Session.ID, "1.0.0", archive.Session.HarnessKind, nil)
			requireNoError(t, err)
			defer relay.Shutdown()
			_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{})
			requireNoError(t, err)
			if tc.drop != "" {
				submit := func(prefix string, cmd core.RelayCommand) string {
					t.Helper()
					key, err := core.NewCommandID(prefix)
					requireNoError(t, err)
					response := relay.Handle(core.RelayRequestEnvelope{
						RequestID:       key,
						ProtocolVersion: core.RelayProtocolVersion,
						Request:         core.RelayRequestSubmit{CommandID: key, Command: cmd},
					})
					ok, _ := response.Body.(core.RelayResponseBodyOk)
					if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !accepted {
						t.Fatalf("%s: %#v", key, response.Body)
					}
					return key
				}
				switch tc.drop {
				case "remove":
					submit("remove", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: id})
				case "cancel":
					submit("cancel", core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetQueuedRestart{CommandID: id}})
				}
				id = submit("next", core.RelayCommandPrompt{Prompt: textPrompt("next task")})
			}
			claimed, err := relay.ClaimPendingCommands(true)
			requireNoError(t, err)
			if len(claimed) != 1 || claimed[0].CommandID != id {
				t.Fatalf("claimed %+v", claimed)
			}
			prompt, err := worker.StandInDispatchedPrompt(relay.Root(), claimed[0])
			requireNoError(t, err)
			if tc.wantSlash {
				if len(prompt) != 1 || prompt[0].Text == nil || prompt[0].Text.Text != "/review" {
					t.Fatalf("queued slash changed: %+v", prompt)
				}
				return
			}
			var history string
			var text []string
			var images, files int
			for _, block := range prompt {
				switch {
				case block.Resource != nil && block.Resource.Resource.TextResourceContents != nil:
					history += block.Resource.Resource.TextResourceContents.Text
				case block.Image != nil:
					images++
					if block.Image.Data != png || block.Image.URI != nil {
						t.Fatalf("unresolved image %+v", block.Image)
					}
				case block.Text != nil:
					line := block.Text.Text
					if line == "/review" {
						t.Fatal("reissued slash command")
					}
					isFile := strings.HasPrefix(line, "Attached file: task.txt ")
					if !isFile || tc.drop == "" {
						text = append(text, line)
					}
					if isFile {
						files++
						_, path, _ := strings.Cut(line, " at ")
						data, err := os.ReadFile(path)
						requireNoError(t, err)
						if string(data) != string(file) {
							t.Fatalf("resolved file = %q", data)
						}
					}
				default:
					t.Fatalf("unexpected block %+v", block)
				}
			}
			if tc.drop == "empty" {
				if history != "" {
					t.Fatalf("unexpected history %q", history)
				}
			} else if !strings.Contains(history, mjimport.HandoffPreamble) || !strings.Contains(history, tc.wantText) || strings.Contains(history, "interrupted task is unavailable") {
				t.Fatalf("unexpected history %q", history)
			}
			if tc.drop != "" {
				want := []string{"next task"}
				if !tc.quota.IsEmpty() {
					want = []string{core.QuotaReplayNote, "earlier quota input", "next task"}
				}
				if tc.drop != "empty" && !strings.Contains(history, "shared prior turn") || strings.Contains(history, "inspect this") || images != tc.wantImages || files != tc.wantFiles || !slices.Equal(text, want) {
					t.Fatalf("history %q, images %d, files %d, text %q", history, images, files, text)
				}
				return
			}
			if images != tc.wantImages || files != tc.wantFiles || len(text) != 1+files || text[len(text)-1] != core.RestartRecoveryNote {
				t.Fatalf("dispatched %d images, %d files, text %q", images, files, text)
			}
		})
	}
}

// Quota retries accumulate multiple turns. The per-message image limit
// must never prevent a recovery receipt from checking all their blobs.
func TestParentAttachmentsIncludeRetainedTurns(t *testing.T) {
	image, err := json.Marshal(projectedImagePrompt().Content[0])
	requireNoError(t, err)
	seed := core.RestoredRelaySeed{Mailbox: &core.CanonicalMailbox{QuotaInput: core.CanonicalQuotaInput{
		Pending: slices.Repeat([]json.RawMessage{image}, core.MaxImages),
		Claimed: map[string][]json.RawMessage{"first": {image}},
		Steered: map[string][]json.RawMessage{"second": {image}},
	}}}
	groups, err := parentAttachments(&seed)
	requireNoError(t, err)
	if len(groups) != 1 || groups[0].promptID != "" || len(groups[0].images) != core.MaxImages+2 {
		t.Fatalf("retained attachments = %+v", groups)
	}
}

// A stale capture can predate consumption or /clear. A matching capture
// can still have pending input even when the projection's queue is empty.
func TestParentQuotaInputRequiresMatchingFrontier(t *testing.T) {
	projected := resumeOriginClaudePriorSnapshot()
	archived := projected
	quota := core.CanonicalQuotaInput{Pending: []json.RawMessage{json.RawMessage(`{"type":"text","text":"prior input"}`)}}
	archived.Mailbox = &core.CanonicalMailbox{
		QuotaInput:         quota,
		DeliveredEventKeys: map[string]uint64{"unrelated": 1},
	}
	archive := parentRecoveryCopy{archived: &archived}
	mirror := parentRecoveryCopy{fields: &core.SyncWorkerFields{
		Ordinal: archived.EventFrontier,
		Mailbox: core.CheckpointMailboxRead{Mailbox: *archived.Mailbox},
	}}
	for _, recovery := range []parentRecoveryCopy{archive, mirror} {
		advanced := projected
		advanced.EventFrontier++
		recovery.restoreProjectedMailbox(&advanced, parentRestartHandoff)
		if advanced.Mailbox != nil {
			t.Fatal("restored quota input from an earlier event")
		}
		current := projected
		recovery.restoreProjectedMailbox(&current, parentRestartHandoff)
		if !reflect.DeepEqual(current.Mailbox, &core.CanonicalMailbox{QuotaInput: quota}) {
			t.Fatalf("expected only pending quota input, got %+v", current.Mailbox)
		}
	}
	diverged := projected
	diverged.EventFrontierDigest = strings.Repeat("b", 64)
	archive.restoreProjectedMailbox(&diverged, parentRestartHandoff)
	if diverged.Mailbox != nil {
		t.Fatal("restored quota input from a different event at the same ordinal")
	}
	fallback := archived
	archive.restoreProjectedMailbox(&fallback, parentRestartHandoff)
	if fallback.Mailbox != archived.Mailbox {
		t.Fatal("replaced the archive fallback mailbox")
	}
}
