package controller

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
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
	for _, tc := range []struct {
		name                  string
		input                 []json.RawMessage
		fromHistory           bool
		wantText              string
		wantImages, wantFiles int
	}{
		{"slash command in history", []json.RawMessage{json.RawMessage(`{"type":"text","text":"/review"}`)}, true, "/review", 0, 0},
		{"text and image", []json.RawMessage{json.RawMessage(`{"type":"text","text":"inspect this"}`), imageBlock}, false, "inspect this", 1, 0},
		{"file alone in history", []json.RawMessage{fileBlock}, true, "", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := resumeOriginClaudePriorSnapshot()
			id := core.RestartContinuationID("original")
			q := core.CanonicalQueuedPrompt{CommandID: id, Content: tc.input}
			if tc.fromHistory {
				prior.Transcript[0].StableID = "user:original"
				prior.Transcript[0].Body = core.CanonicalTranscriptBodyUser{Content: tc.input}
				q.Content = []json.RawMessage{note}
			}
			prior.QueuedPrompts = []core.CanonicalQueuedPrompt{q}
			seed, err := checkpoint.RelaySeedForRestore(&prior, core.HarnessKindCodex, false, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			missing, err := seedParentRestarts(&seed, &prior, 8192)
			requireNoError(t, err)
			if len(missing) != 0 {
				t.Fatalf("reported missing input for %v", missing)
			}
			archive := CheckpointArchiveInput(strings.Repeat("a", 32), prior.EventFrontier, nil, artifacts)
			archive.CanonicalSession.Transcript = prior.Transcript
			spec := checkpoint.CheckpointRestoreSpec{
				ArchivePath:        filepath.Join(t.TempDir(), "parent.hel.zip"),
				WorkspaceRoot:      t.TempDir(),
				RelayRoot:          t.TempDir(),
				RestoreAttachments: true,
				QueuePolicy:        checkpoint.QueueRestorePolicyRestore,
			}
			_, err = checkpoint.WriteArchiveAtomic(spec.ArchivePath, &archive)
			requireNoError(t, err)
			_, err = checkpoint.RestoreMissingParentCheckpoint(&spec, nil, &seed)
			requireNoError(t, err)
			relay, err := worker.DurableRelayOpenForHarness(spec.RelayRoot, archive.Session.ID, "1.0.0", archive.Session.HarnessKind, nil)
			requireNoError(t, err)
			defer relay.Shutdown()
			_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{})
			requireNoError(t, err)
			claimed, err := relay.ClaimPendingCommands(true)
			requireNoError(t, err)
			if len(claimed) != 1 || claimed[0].CommandID != id {
				t.Fatalf("claimed %+v", claimed)
			}
			prompt, err := worker.StandInDispatchedPrompt(relay.Root(), claimed[0])
			requireNoError(t, err)
			var history string
			var text []string
			var images, files int
			for _, block := range prompt {
				switch {
				case block.Resource != nil && block.Resource.Resource.TextResourceContents != nil:
					history = block.Resource.Resource.TextResourceContents.Text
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
					text = append(text, line)
					if strings.HasPrefix(line, "Attached file: task.txt ") {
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
			if !strings.Contains(history, mjimport.HandoffPreamble) || !strings.Contains(history, tc.wantText) || strings.Contains(history, "interrupted task is unavailable") {
				t.Fatalf("unexpected history %q", history)
			}
			if images != tc.wantImages || files != tc.wantFiles || len(text) == 0 || text[len(text)-1] != core.RestartRecoveryNote {
				t.Fatalf("dispatched %d images, %d files, text %q", images, files, text)
			}
		})
	}
}
