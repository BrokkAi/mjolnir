package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Command IDs the fixtures use; admission only accepts well-formed ones.
const (
	idP  = "started-prompt"
	idC  = "started-config"
	idQ1 = "queued-prompt"
	idX  = "new-prompt"
	idXC = "new-config"
	// imageData is a queued image's payload, which no preview may carry.
	imageData = "aW1hZ2UtYnl0ZXMtdGhhdC1tdXN0LW5vdC1sZWFr"
)

// capturedHead describes a source capture: the work it started, the queue
// behind it, and what only the capture has seen.
type capturedHead struct {
	// started is the command the capture lists ahead of the queue: idP, an
	// unsent prompt, or idC, a started configuration change; "" for none.
	started string
	queued  bool
	// startedAfterConfirm: the started command was still queued when the
	// person confirmed, and the confirmation lists it as queued.
	startedAfterConfirm bool
	// extra is a command only the capture has seen: "prompt" or "config"
	// behind the queue, or "config-ahead" in front of it.
	extra  string
	parked bool
	// image puts an image block in every prompt the fixture queues.
	image bool
}

// carried and queued are the command IDs a correct classification finds.
func (h capturedHead) wantCarried() []string {
	if h.started == "" || h.startedAfterConfirm {
		return nil
	}
	return []string{h.started}
}

func (h capturedHead) wantQueued() []string {
	var ids []string
	if h.startedAfterConfirm {
		ids = append(ids, h.started)
	}
	if h.queued {
		ids = append(ids, idQ1)
	}
	return ids
}

func promptIDs(commands []core.MaterializedQueuedPrompt) []string {
	var ids []string
	for i := range commands {
		ids = append(ids, commands[i].CommandID)
	}
	return ids
}

func TestCrossTargetMoveCarriesTheStartedHeadOfTheCapturedQueue(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	const changed = "pending queue changed before checkpoint capture"
	for _, tc := range []struct {
		name    string
		head    capturedHead
		refused bool
	}{
		{"prompt", capturedHead{started: idP}, false},
		{"prompt-with-tail", capturedHead{started: idP, queued: true}, false},
		{"config", capturedHead{started: idC}, false},
		{"config-with-tail", capturedHead{started: idC, queued: true}, false},
		{"parked-prompt-with-tail", capturedHead{started: idP, queued: true, parked: true}, false},
		{"parked-config-with-tail", capturedHead{started: idC, queued: true, parked: true}, false},
		{"image-prompt-with-tail", capturedHead{started: idP, queued: true, image: true}, false},
		// A confirmed queued configuration change that started before the
		// capture is still queued work: the person's choice applies to it.
		{"queued-config-started-since", capturedHead{started: idC, startedAfterConfirm: true}, false},
		{"unchanged", capturedHead{queued: true}, false},
		{"appended-prompt", capturedHead{queued: true, extra: "prompt"}, true},
		{"new-prompt", capturedHead{extra: "prompt"}, true},
		{"appended-config", capturedHead{queued: true, extra: "config"}, true},
		{"config-ahead-of-the-queue", capturedHead{queued: true, extra: "config-ahead"}, true},
		{"prompt-then-appended-prompt", capturedHead{started: idP, queued: true, extra: "prompt"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := moveWithCapturedHead(t, tc.name, tc.head)
			before, beforeGeneration, err := store.LoadMaterializedSessionWithGeneration(f.id)
			requireNoError(t, err)
			err = f.validate(t)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), changed) {
					t.Fatalf("expected queue change refusal, got %v", err)
				}
				// A refusal commits nothing: the source's journal and
				// projection stand exactly as the capture left them.
				after, afterGeneration, err := store.LoadMaterializedSessionWithGeneration(f.id)
				requireNoError(t, err)
				if afterGeneration != beforeGeneration || !reflect.DeepEqual(before, after) {
					t.Fatalf("a refused validation changed the source projection:\nbefore %+v\nafter  %+v", before, after)
				}
				if len(f.prep.CarriedCommands) != 0 || len(f.op.AcceptedPreparation.CarriedCommands) != 0 {
					t.Fatalf("a refused validation stamped %v", f.op.AcceptedPreparation.CarriedCommands)
				}
				return
			}
			requireNoError(t, err)
			want := tc.head.wantCarried()
			if got := promptIDs(f.prep.CarriedCommands); !slices.Equal(got, want) {
				t.Fatalf("carried in the validated preparation = %v, want %v", got, want)
			}
			if got := promptIDs(f.op.AcceptedPreparation.CarriedCommands); !slices.Equal(got, want) {
				t.Fatalf("carried in the accepted preparation = %v, want %v", got, want)
			}
			stored, err := store.LoadMoveOperation(f.id)
			requireNoError(t, err)
			if got := promptIDs(stored.AcceptedPreparation.CarriedCommands); !slices.Equal(got, want) {
				t.Fatalf("carried in the stored operation = %v, want %v", got, want)
			}

			// A retry's confirmation lists the carried work apart from the
			// queue, now that the restore has settled the unsent prompt and
			// the cut can no longer prove it.
			f.op.Phase = core.MovePhaseFailed
			requireNoError(t, store.SaveMoveOperation(f.op))
			retry, err := f.c.moveConfirmation(&f.op.Selection, nil)
			requireNoError(t, err)
			if retry.active {
				t.Fatal("a captured retry is not active")
			}
			if got := promptIDs(retry.carried); !slices.Equal(got, want) {
				t.Fatalf("retry preview carried = %v, want %v", got, want)
			}
			if got := promptIDs(retry.queued); !slices.Equal(got, tc.head.wantQueued()) {
				t.Fatalf("retry preview queued = %v, want %v", got, tc.head.wantQueued())
			}
			if tc.head.image {
				// The preview, as preparation shows it, and the stored stamp
				// hold a placeholder, never the image bytes of the capture.
				ReplaceQueuedImagesWithPlaceholders(retry.carried)
				ReplaceQueuedImagesWithPlaceholders(retry.queued)
				for name, commands := range map[string][]core.MaterializedQueuedPrompt{
					"stored carried": stored.AcceptedPreparation.CarriedCommands,
					"retry carried":  retry.carried,
					"retry queued":   retry.queued,
				} {
					encoded, err := core.SerdeJSON(commands)
					requireNoError(t, err)
					if !strings.Contains(string(encoded), "[Image attachment: image/png]") || strings.Contains(string(encoded), imageData) {
						t.Fatalf("%s shows %s, want the image placeholder and no image data", name, encoded)
					}
				}
			}
		})
	}
}

// capturedHeadFixture is a Move whose source was captured by a live mirror
// generation, ready for validateMoveGeneration.
type capturedHeadFixture struct {
	c    *Controller
	id   string
	op   *core.MoveOperation
	prep *core.MovePreparation
}

func (f *capturedHeadFixture) validate(t *testing.T) error {
	t.Helper()
	manager := sessionruntime.SessionManagerControl{SessionGate: store.WorkerTestGate()}
	return store.WorkerTestScopeAsync(t.Context(), f.id, func(ctx context.Context) error {
		return f.c.validateMoveGeneration(ctx, f.op, f.prep, &manager, core.ProcessExecutor{})
	})
}

func moveWithCapturedHead(t *testing.T, id string, head capturedHead) *capturedHeadFixture {
	t.Helper()
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateClosing
	session.TargetTemplateID = "source-host"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), "worker", id)}
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	config.Targets["source-host"] = core.TargetTemplateLocalBare{}
	config.Targets["dest-host"] = core.TargetTemplateLocalPodman{ContainerTemplate: containerTarget(core.ReleaseContainerImage, core.ImagePullPolicyAuto)}
	config.Bundles[session.BundleID] = store.LocalBundle(t.TempDir())
	requireNoError(t, config.Save())
	c := preflightController(config, session)
	requireNoError(t, store.SaveState(&c.State))
	op := SourceRecoveryOperation(&session)
	op.OperationID = "move-" + id
	recovery := session
	if head.parked {
		// The capture of a parked source leaves the record closing and
		// remembers the parked one for the destination.
		recovery.State = core.SessionStateParked
	}
	op.RecoverySession = &recovery
	op.Selection.ProfileID = &session.LastProfile
	op.Selection.TargetTemplateID = fixtureStr("dest-host")

	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	commands := map[string]core.RelayCommand{
		idP:  core.RelayCommandPrompt{Prompt: textPrompt("work")},
		idC:  core.RelayCommandSetConfig{Key: "model", Value: "opus"},
		idQ1: core.RelayCommandPrompt{Prompt: textPrompt("later")},
		idX:  core.RelayCommandPrompt{Prompt: textPrompt("new")},
		idXC: core.RelayCommandSetConfig{Key: "effort", Value: "high"},
	}
	if head.image {
		for _, id := range []string{idP, idQ1} {
			commands[id] = core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
				textPrompt("look")[0],
				{Kind: acpschema.ContentBlockKindImage, Image: &acpschema.ImageContent{MimeType: "image/png", Data: imageData}},
			}}
		}
	}
	var ordinal uint64
	var queue []core.CanonicalQueuedPrompt
	// project records the command in the source's journal as it happened.
	project := func(commandID string) {
		ordinal = mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: commandID, Command: commands[commandID], CreatedAtMs: 100})
	}
	start := func(commandID string) {
		ordinal = mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: commandID, StartedAtMs: 101})
	}
	// list puts the command in the capture's queue. A command only the
	// capture has seen is ahead of the journal the projection holds.
	list := func(commandID string, journaled bool) {
		content, err := transcript.QueuedCommandContent(commandID, commands[commandID])
		requireNoError(t, err)
		queue = append(queue, core.CanonicalQueuedPrompt{CommandID: commandID, QueuedAtMs: 100, Kind: core.QueueKind(commands[commandID]), Content: content})
		if !journaled {
			ordinal++
		}
	}
	if head.started != "" {
		project(head.started)
		if !head.startedAfterConfirm {
			start(head.started)
		}
	}
	if head.queued {
		project(idQ1)
	}
	confirmation, err := c.moveConfirmation(&op.Selection, nil)
	requireNoError(t, err)
	if want := head.started == idP && !head.startedAfterConfirm; confirmation.active != want {
		t.Fatalf("active = %v, want %v", confirmation.active, want)
	}
	if got := promptIDs(confirmation.queued); !slices.Equal(got, head.wantQueued()) || len(confirmation.carried) != 0 {
		t.Fatalf("confirmation queued %v carried %v, want queued %v and nothing carried", got, promptIDs(confirmation.carried), head.wantQueued())
	}
	if head.startedAfterConfirm {
		start(head.started)
	}
	if head.started != "" {
		list(head.started, true)
	}
	if head.extra == "config-ahead" {
		list(idXC, false)
	}
	if head.queued {
		list(idQ1, true)
	}
	switch head.extra {
	case "prompt":
		list(idX, false)
	case "config":
		list(idXC, false)
	}
	prep := core.MovePreparation{Selection: op.Selection, Active: confirmation.active, QueuedCommands: confirmation.queued}
	accepted := prep
	op.AcceptedPreparation = &accepted
	op.ConfigurationFingerprint, err = c.moveConfigurationFingerprint(&op.Selection)
	requireNoError(t, err)
	requireNoError(t, store.SaveMoveOperation(&op))

	fields := core.SyncWorkerFields{Ordinal: ordinal, QueuedPrompts: &queue}
	files := MirrorGitParts(id, []string{"project"})
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	data, err := core.SerdeJSON(fields)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fixture-fields"), data, 0600))
	files[len(files)-1] = wholeFileManifestEntry("fields.json", "fixture-fields", data)
	manifest := checkpoint.Manifest{WorkerFieldsOrdinal: ordinal, Files: files, RepositoriesCovered: []string{"project"}, Trigger: "test", Git: core.GitCaptureCaptured{}}
	publishTestGeneration(t, id, 1, "one", mustMarshalManifest(t, &manifest))
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	return &capturedHeadFixture{c: c, id: id, op: &op, prep: &prep}
}

// The queue choice governs the queued commands only. Admission sends the
// started work that was carried under both choices, ahead of the queue.
func TestMoveAdmissionSendsCarriedWorkWhateverTheQueueChoice(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name    string
		started string
		discard []string
		start   []string
	}{
		{"prompt", idP, []string{idP}, []string{idP, idQ1}},
		{"config", idC, []string{idC}, []string{idC, idQ1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := moveWithCapturedHead(t, "admit-"+tc.name, capturedHead{started: tc.started, queued: true})
			requireNoError(t, f.validate(t))
			// Past the restore, the destination owns the session and the
			// admission reads the queue from the confirmation.
			f.op.QueueAdmissionStarted = true
			for queue, want := range map[core.ResumeQueueDisposition][]string{
				core.ResumeQueueDispositionDiscard: tc.discard,
				core.ResumeQueueDispositionStart:   tc.start,
			} {
				f.op.Queue = queue
				captured, err := f.c.moveMirrorQueue(f.op)
				requireNoError(t, err)
				var got []string
				for _, entry := range captured.submitted(queue) {
					got = append(got, entry.CommandID)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("queue choice %v admits %v, want %v", queue, got, want)
				}
				// A capture without a mirror cut splits by the same rule.
				legacy := splitCapturedMoveQueue(slices.Concat(captured.carried, captured.queuedPrompts), nil, f.op.AcceptedPreparation)
				got = nil
				for _, entry := range legacy.submitted(queue) {
					got = append(got, entry.CommandID)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("queue choice %v admits %v from a legacy capture, want %v", queue, got, want)
				}
			}
		})
	}
}

// A queued block is a decoded object when it comes from the projection and
// raw JSON when it comes from a capture; the preview hides images in both.
func TestReplaceQueuedImagesWithPlaceholdersHandlesDecodedAndRawBlocks(t *testing.T) {
	text := map[string]any{"type": "text", "text": "look"}
	placeholder := func(mime string) map[string]any {
		return map[string]any{"type": "text", "text": "[Image attachment: " + mime + "]"}
	}
	commands := []core.MaterializedQueuedPrompt{{CommandID: "p", Kind: core.QueuedCommandKindPrompt{}, Content: []any{
		map[string]any{"type": "image", "mimeType": "image/png", "data": imageData},
		map[string]any{"type": "image", "mime_type": "image/jpeg", "data": imageData},
		map[string]any{"type": "image", "data": imageData},
		text,
		json.RawMessage(`{"type":"image","mimeType":"image/png","data":"` + imageData + `"}`),
		json.RawMessage(`{"type":"image","mime_type":"image/gif","data":"` + imageData + `"}`),
		json.RawMessage(`{"type":"image","data":"` + imageData + `"}`),
		json.RawMessage(`{"type":"text","text":"look"}`),
		json.RawMessage(`"image"`),
		json.RawMessage(`null`),
		"image",
	}}}
	ReplaceQueuedImagesWithPlaceholders(commands)
	want := []any{
		placeholder("image/png"), placeholder("image/jpeg"), placeholder("image"), text,
		placeholder("image/png"), placeholder("image/gif"), placeholder("image"),
		json.RawMessage(`{"type":"text","text":"look"}`), json.RawMessage(`"image"`), json.RawMessage(`null`), "image",
	}
	if got := commands[0].Content; !reflect.DeepEqual(got, want) {
		t.Fatalf("content = %#v\nwant %#v", got, want)
	}
}
