// Port of three resume tests of
// mj-controller/src/controller/resume/tests.rs that drive the parent repair
// and the destination lookup: which steering hold wins, where a resume into a
// missing container goes, and which source a direct Move resumes from.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestMissingParentRepairPrefersTheProjectionSteeringHold(t *testing.T) {
	const child = "MJ_TEST_PROJECTED_STEERING_CHILD"
	if !resumeOriginTestsInChild(t, child) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	requireNoError(t, store.SaveSession(&session))

	archived := resumeOriginClaudePriorSnapshot()
	archived.QueuedPrompts = []core.CanonicalQueuedPrompt{{
		CommandID:  "held-prompt",
		Content:    []json.RawMessage{json.RawMessage(`{"text":"held","type":"text"}`)},
		QueuedAtMs: 1,
	}}
	archived.UncertainSteering = &core.CanonicalUncertainSteering{
		CommandID:      "steer-archive",
		ActivePromptID: "first",
		QueuedPromptID: "held-prompt",
		Message:        ctlStr("archived hold"),
	}
	projection, err := transcript.MaterializedSessionFromCanonical(sessionID, &archived)
	requireNoError(t, err)
	requireNoError(t, store.SaveMaterializedSession(&projection))

	ordinal := projection.AppliedEventOrdinal + 1
	previousDigest := projection.AppliedEventDigest
	queuedDigest := strings.Repeat("1", 64)
	firstDigest := strings.Repeat("3", 64)
	projected := core.SteeringOperation{
		CommandID:      "steer-projected",
		ActivePromptID: "first",
		QueuedPromptID: "held-prompt",
		Status:         core.SteeringStatusPending,
		Message:        nil,
	}
	generation, err := store.ReadProjectionGeneration(sessionID)
	requireNoError(t, err)
	_, err = store.ApplyProjectionPage(sessionID, generation, func(page *store.ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(ordinal, previousDigest, queuedDigest, &core.MaterializedSessionMutation{
			Steering: core.SteeringEventQueued{Operation: projected},
		}); err != nil {
			return struct{}{}, err
		}
		if _, err := page.Apply(ordinal+1, queuedDigest, firstDigest, &core.MaterializedSessionMutation{
			Steering: core.SteeringEventDeliveryUnconfirmed{CommandID: "steer-projected", Message: "worker reported uncertain"},
		}); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	requireNoError(t, err)

	recovered, lost, err := currentParentProjection(sessionID, parentRecoveryCopy{archived: &archived}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
	requireNoError(t, err)
	if len(lost) != 0 {
		t.Fatalf("lost = %q", lost)
	}
	hold := recovered.UncertainSteering
	if hold == nil {
		t.Fatal("the projection hold replaces the older copy")
	}
	if hold.CommandID != "steer-projected" {
		t.Fatalf("hold command = %q, want steer-projected", hold.CommandID)
	}
	if hold.Message == nil || *hold.Message != "worker reported uncertain" {
		t.Fatalf("hold message = %v, want %q", hold.Message, "worker reported uncertain")
	}

	// A projected resolution suppresses the archive's stale hold.
	ordinal += 2
	previousDigest = firstDigest
	secondDigest := strings.Repeat("2", 64)
	generation, err = store.ReadProjectionGeneration(sessionID)
	requireNoError(t, err)
	_, err = store.ApplyProjectionPage(sessionID, generation, func(page *store.ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(ordinal, previousDigest, secondDigest, &core.MaterializedSessionMutation{
			Steering: core.SteeringEventResolveCompleted{},
		}); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	resolved, _, err := currentParentProjection(sessionID, parentRecoveryCopy{archived: &archived}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
	requireNoError(t, err)
	if resolved.UncertainSteering != nil {
		t.Fatalf("the projected resolution left a hold: %#v", resolved.UncertainSteering)
	}
}

func parentRestartTask(t *testing.T, q core.CanonicalQueuedPrompt) string {
	t.Helper()
	cmd, err := q.RelayCommand()
	requireNoError(t, err)
	blocks, _ := core.RelayCommandPromptBlocksForCommand(cmd, q.CommandID)
	if !q.PreparedRestart || len(blocks) < 2 || blocks[0].Resource == nil {
		t.Fatalf("unprepared restart %s: %+v", q.CommandID, blocks)
	}
	last := blocks[len(blocks)-1].Text
	task := blocks[0].Resource.Resource.TextResourceContents
	if task == nil || task.URI != core.HiddenPromptContextURI || last == nil || last.Text != core.RestartRecoveryNote {
		t.Fatalf("expected historical context and recovery note for %s: %+v", q.CommandID, blocks)
	}
	return task.Text
}

func TestSeedParentRestartsRecoversMatchingInputAndKeepsLaterInstructions(t *testing.T) {
	prior := resumeOriginClaudePriorSnapshot()
	prior.Transcript[0].StableID = "user:original"
	later := prior.Transcript[0]
	later.Position, later.StableID = 3, "user:later"
	later.Body = core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"use blue"}`)}}
	prior.Transcript = append(prior.Transcript, later)
	id := core.RestartContinuationID(core.RestartContinuationID("original"))
	pending := "pending context"
	seed := core.RestoredRelaySeed{PendingPromptContext: &pending, QueuedPrompts: []core.CanonicalQueuedPrompt{{CommandID: id}}}
	missing, err := seedParentRestarts(&seed, &prior, 8192, nil)
	requireNoError(t, err)
	if task := parentRestartTask(t, seed.QueuedPrompts[0]); len(missing) != 0 || !strings.Contains(task, "work") || strings.Contains(task, "use blue") {
		t.Fatalf("wrong interrupted task %q, missing %v", task, missing)
	}
	if history := seed.PendingPromptContext; history == nil || !strings.Contains(*history, "pending context") || !strings.Contains(*history, "use blue") {
		t.Fatalf("handoff lost context: %v", history)
	}

	// A second repair can see the prepared blocks via the durable
	// projection, which stores no worker dispatch flag.
	projection := transcript.MaterializedQueuedPromptsFromCanonical(seed.QueuedPrompts)
	again := core.RestoredRelaySeed{}
	again.QueuedPrompts, err = transcript.CanonicalQueuedPromptsFromMaterialized(projection)
	requireNoError(t, err)
	missing, err = seedParentRestarts(&again, &prior, 8192, nil)
	requireNoError(t, err)
	if len(missing) != 0 || !reflect.DeepEqual(again.QueuedPrompts, seed.QueuedPrompts) {
		t.Fatalf("second repair changed task: %+v, missing %v", again.QueuedPrompts, missing)
	}
}

func TestSeedParentRestartsDoesNotRecoverAcrossClear(t *testing.T) {
	prior := resumeOriginClaudePriorSnapshot()
	prior.Transcript[0].StableID = "user:original"
	prior.Transcript[1].StableID = core.ContextBoundaryPrefix + "clear"
	id := core.RestartContinuationID("original")
	seed := core.RestoredRelaySeed{QueuedPrompts: []core.CanonicalQueuedPrompt{{CommandID: id}}}
	missing, err := seedParentRestarts(&seed, &prior, 8192, nil)
	requireNoError(t, err)
	if got := parentRestartTask(t, seed.QueuedPrompts[0]); !reflect.DeepEqual(missing, []string{id}) || !strings.Contains(got, "interrupted task is unavailable") {
		t.Fatalf("replacement %q, missing %v", got, missing)
	}
}

func TestSeedParentRestartsPreservesWakeWrapperAndSkipsOtherPrompts(t *testing.T) {
	prior := resumeOriginClaudePriorSnapshot()
	id := core.RestartContinuationID(core.GeneratedPromptMailboxWake.CommandID("01234567"))
	queued := []core.CanonicalQueuedPrompt{
		{CommandID: core.RestartContinuationID("slash"), Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"/help"}`)}},
		{CommandID: "ordinary", Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"next"}`)}},
		{CommandID: id, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"<untrusted-mailbox-events>\nwake\n</untrusted-mailbox-events>"}`)}},
	}
	seed := core.RestoredRelaySeed{QueuedPrompts: append([]core.CanonicalQueuedPrompt(nil), queued...)}
	missing, err := seedParentRestarts(&seed, &prior, 8192, nil)
	requireNoError(t, err)
	task := parentRestartTask(t, seed.QueuedPrompts[2])
	if len(missing) != 0 || !reflect.DeepEqual(seed.QueuedPrompts[:2], queued[:2]) || !strings.Contains(task, "<untrusted-mailbox-events>\nwake\n</untrusted-mailbox-events>") {
		t.Fatalf("queue %+v, missing %v, task %q", seed.QueuedPrompts, missing, task)
	}
}

// Native recovery requires a previously restarted wake. A history handoff
// can supply the original wake too. Without either, restarted wakes are lost.
func TestMissingParentRepairRestoresWakesByRestartContext(t *testing.T) {
	const child = "MJ_TEST_RESTARTED_WAKE_CHILD"
	if !resumeOriginTestsInChild(t, child) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	requireNoError(t, store.SaveSession(&session))
	wake := core.GeneratedPromptMailboxWake.CommandID("01234567")
	first := core.RestartContinuationID(wake)
	second := core.RestartContinuationID(first)
	content := []json.RawMessage{json.RawMessage(`{"text":"wake","type":"text"}`)}
	copies := []struct {
		kind  string
		holds func(savedID string) parentRecoveryCopy
	}{
		{"archive", func(savedID string) parentRecoveryCopy {
			archived := resumeOriginClaudePriorSnapshot()
			archived.QueuedPrompts = []core.CanonicalQueuedPrompt{{CommandID: savedID, Content: content, QueuedAtMs: 1}}
			return parentRecoveryCopy{archived: &archived}
		}},
		{"mirror", func(savedID string) parentRecoveryCopy {
			return parentRecoveryCopy{fields: &core.SyncWorkerFields{Mailbox: core.CheckpointMailboxRead{WakePrompts: map[string][]json.RawMessage{savedID: content}}}}
		}},
	}
	for _, recoveryCopy := range copies {
		for _, step := range []struct {
			saved, queued string
			restart       parentRestartContext
			restored      bool
		}{
			{saved: wake, queued: wake, restart: parentRestartNative, restored: true},
			{saved: wake, queued: wake, restart: parentRestartUnavailable, restored: true},
			{saved: wake, queued: first, restart: parentRestartNative, restored: false},
			{saved: first, queued: second, restart: parentRestartNative, restored: true},
			{saved: first, queued: second, restart: parentRestartUnavailable, restored: false},
			{saved: first, queued: first, restart: parentRestartUnavailable, restored: false},
			{saved: wake, queued: first, restart: parentRestartHandoff, restored: true},
			{saved: first, queued: second, restart: parentRestartHandoff, restored: true},
		} {
			projection := core.MaterializedSessionEmpty(sessionID)
			projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: step.queued, QueuedAtMs: 1}}
			requireNoError(t, store.SaveMaterializedSession(&projection))
			recovered, lost, err := currentParentProjection(sessionID, recoveryCopy.holds(step.saved), step.restart, checkpoint.QueueRestorePolicyRestore)
			requireNoError(t, err)
			wantQueue := []core.CanonicalQueuedPrompt{}
			wantLost := []string{step.queued}
			if step.restored {
				wantQueue = []core.CanonicalQueuedPrompt{{CommandID: step.queued, Content: content, QueuedAtMs: 1}}
				wantLost = nil
			}
			if !reflect.DeepEqual(recovered.QueuedPrompts, wantQueue) || !reflect.DeepEqual(lost, wantLost) {
				t.Fatalf("%s copy holding %s, projection queuing %s, restart context %v: queue = %+v, lost = %q; want %+v, %q",
					recoveryCopy.kind, step.saved, step.queued, step.restart, recovered.QueuedPrompts, lost, wantQueue, wantLost)
			}
		}
	}
}

func TestResumeRunningRemoteMissingContainerEntersRetainedCheckoutRepair(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	controller := retainedMissingContainerController(t, id, func(*core.SessionRecord) {})
	missingContainer := missingContainerExecutor()
	accepted := false
	err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
			ctx,
			id,
			"codex",
			"podman",
			store.SessionResumeOptions{AdditionalMounts: nil, ResourceAllocation: nil, DiscardQueue: false},
			nil,
			missingContainer,
			func() { accepted = true },
		)
		return err
	})
	if err == nil {
		t.Fatal("resuming into a missing container succeeded")
	}
	if !accepted {
		t.Fatalf("did not enter repair: %s", alternateErrorText(err))
	}
	if !strings.Contains(alternateErrorText(err), "no recovery copy holds the missing parent history") {
		t.Fatal(alternateErrorText(err))
	}
}

func retainedMissingContainerController(t *testing.T, id string, edit func(*core.SessionRecord)) *Controller {
	t.Helper()
	session := store.CheckpointTestSession(id)
	container, err := core.ResourceName(id)
	requireNoError(t, err)
	session.Target = core.TargetLocatorSshPodman{
		Host:        "builder.test",
		ContainerID: container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorHostPath{
			Path:     "/retained",
			Helper:   []string{},
			Resource: "retained",
		},
		BorrowedFrom: nil,
	}
	projectDirectory := "/retained/project"
	session.ProjectDirectory = &projectDirectory
	edit(&session)
	config := ResumeCompatibilityConfig()
	var containerTemplate core.ContainerTemplate
	requireNoError(t, json.Unmarshal([]byte("{}"), &containerTemplate))
	config.Targets["podman"] = core.TargetTemplateSshPodman{
		SSH:               core.SshConnection{Host: "builder.test", ExtraArgs: []string{}},
		ContainerTemplate: containerTemplate,
	}
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)
	controller := &Controller{Config: config, State: state}
	requireNoError(t, store.SaveState(&controller.State))
	return controller
}

// missingContainerExecutor answers the two probes that classify the retained
// environment and fails every later command, which is the container recreation
// Resume starts once it has accepted the repair.
func missingContainerExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "check for Mjolnir session container":
			return core.CommandOutput{Stdout: []byte("[]")}, nil
		case "probe retained environment directory":
			return core.CommandOutput{Status: 0, Stdout: []byte("present\n"), Stderr: []byte{}}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command before repair: %s", command.Purpose)
		}
	}}
}

// #1759 item 1: a session that names no native conversation needs nothing
// native from a recovery copy, so a copy that does not verify must not stop
// Resume from replacing a missing container: the repair goes on to recreate
// it, and rebuilds the relay from durable state afterwards, as
// recoverMissingParentData does for the same session. A session that names a
// conversation still needs a verified copy and keeps its refusal.
func TestResumeMissingContainerWithUnverifiableCopy(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name        string
		native      *string
		wantRefusal bool
	}{
		{name: "no native conversation", native: nil, wantRefusal: false},
		{name: "native conversation", native: ctlStr("native-session"), wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := retainedMissingContainerController(t, id, func(session *core.SessionRecord) {
				session.NativeSessionID = tc.native
				session.Checkpoint = &core.CheckpointMetadata{ArchivePath: filepath.Join(t.TempDir(), "missing.hel.zip"), Sha256: strings.Repeat("0", 64), CreatedAt: "2026-08-14T12:00:00Z"}
			})
			accepted := false
			err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
				_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
					ctx, id, "codex", "podman",
					store.SessionResumeOptions{AdditionalMounts: nil, ResourceAllocation: nil, DiscardQueue: false},
					nil, missingContainerExecutor(), func() { accepted = true },
				)
				return err
			})
			if err == nil {
				t.Fatal("resuming into a missing container succeeded")
			}
			if !accepted {
				t.Fatalf("did not enter repair: %s", alternateErrorText(err))
			}
			refused := strings.Contains(alternateErrorText(err), "No recovery copy could be verified")
			if refused != tc.wantRefusal {
				t.Fatalf("refused for the unverifiable copy = %v, want %v: %s", refused, tc.wantRefusal, alternateErrorText(err))
			}
			// The repair went on when it reached the container's recreation,
			// where the fixture executor fails the first command.
			if reached := strings.Contains(alternateErrorText(err), "unexpected command before repair"); reached == tc.wantRefusal {
				t.Fatalf("reached container recreation = %v, want %v: %s", reached, !tc.wantRefusal, alternateErrorText(err))
			}
		})
	}
}

func TestResumeVerifiesLegacyArchiveOnceForRetainedRepair(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for _, kind := range []string{"parent", "container"} {
		t.Run(kind, func(t *testing.T) {
			id := "0123456789abcdef0123456789abcdef"
			archive := WriteCheckpointGateArchive(t.TempDir(), id, 0)
			var controller *Controller
			var executor *ctlTestExecutor
			target := "local-bare"
			if kind == "parent" {
				session, _ := resumeOriginMissingNativeHistorySession(t, t.TempDir(), id)
				session.Checkpoint = &archive
				controller = missingNativeHistoryController(t.TempDir(), session)
				requireNoError(t, store.SaveState(&controller.State))
				executor = &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
					switch command.Purpose {
					case "probe retained target before Restart":
						return core.CommandOutput{}, nil
					case "probe Mjolnir worker daemon liveness":
						return core.CommandOutput{Stdout: []byte("dead")}, nil
					case "probe Mjolnir worker root":
						return core.CommandOutput{Stdout: []byte("partial")}, nil
					case "probe retained environment directory":
						return core.CommandOutput{Stdout: []byte("present")}, nil
					}
					return core.CommandOutput{}, fmt.Errorf("unexpected probe: %s", command.Purpose)
				}}
			} else {
				target = "podman"
				controller = retainedMissingContainerController(t, id, func(session *core.SessionRecord) {
					session.Checkpoint = &archive
				})
				executor = missingContainerExecutor()
			}
			logs := core.NewCapturedLog()
			previous := slog.Default()
			defer slog.SetDefault(previous)
			slog.SetDefault(slog.New(logs))
			accepted := false
			err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
				_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
					ctx, id, "codex", target, store.SessionResumeOptions{}, nil, executor, func() { accepted = true })
				return err
			})
			if !accepted || err == nil {
				t.Fatalf("expected failure during accepted repair: %v", err)
			}
			verified := 0
			for _, event := range logs.Events() {
				if strings.Contains(event.Text, "verify checkpoint archive contents") {
					verified++
				}
			}
			if verified != 1 {
				t.Fatalf("the archive was verified %d times, want once: %v", verified, err)
			}
		})
	}
}

func TestDirectMoveUsesSourceSnapshotWhenOlderRecoveryCopyFails(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	sourceCheckout := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose != "resolve checkout top level for session keep directory" {
			t.Errorf("purpose = %q, want the keep-directory checkout lookup", command.Purpose)
		}
		return moveKeepDirReply(t, command), nil
	}}
	id := "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	archive := WriteNetworkCheckpointArchive(dir, id, 7)
	legacyCheckpoint := archive
	verified, err := checkpoint.VerifyArchiveStreaming(archive.ArchivePath)
	requireNoError(t, err)
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateStopped
	// A container source: a local one is a Windows session on a Windows host,
	// which refuses resume before it reaches either archive.
	session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("ab", 32), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	projectDirectory := "/source"
	session.ProjectDirectory = &projectDirectory
	stale := archive
	stale.ArchivePath = filepath.Join(dir, "gone.zip")
	session.Checkpoint = &stale
	operation := SourceRecoveryOperation(&session)
	manifest := verified.Manifest
	operation.SourceSnapshot = &core.MoveSourceSnapshot{
		ArchivePath:       archive.ArchivePath,
		Sha256:            archive.Sha256,
		Manifest:          &manifest,
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		UncertainSteering: nil,
	}
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)
	controller := &Controller{Config: core.DefaultConfig(), State: state}
	requireNoError(t, store.SaveState(&controller.State))
	empty := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&empty))

	options := store.SessionResumeOptions{AdditionalMounts: nil, ResourceAllocation: nil, DiscardQueue: false}
	err = store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		_, err := controller.resumeSessionWithOrigin(
			ctx, id, "missing-profile", "missing-target", options, nil, &operation, nil, sourceCheckout, func() {}, nil,
			LifecycleWorker{},
			nil,
		)
		return err
	})
	if err == nil {
		t.Fatal("resuming from the source snapshot succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "missing-profile") {
		t.Fatalf("snapshot branch should reach destination profile lookup: %s", alternateErrorText(err))
	}
	operation.SourceSnapshot = nil
	operation.Checkpoint = &legacyCheckpoint
	err = store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		_, err := controller.resumeSessionWithOrigin(
			ctx, id, "missing-profile", "missing-target", options, nil, &operation, nil,
			&RefusingExecutor{Value: "legacy local archive"}, func() {}, nil,
			LifecycleWorker{},
			nil,
		)
		return err
	})
	if err == nil {
		t.Fatal("resuming from the legacy archive succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "missing-profile") {
		t.Fatalf("legacy archive should not contact its source: %s", alternateErrorText(err))
	}
}

func TestMissingParentRepairRestoresExactMailbox(t *testing.T) {
	if !resumeOriginTestsInChild(t, "MJ_TEST_PROJECTED_MAILBOX_CHILD") {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, t.TempDir(), id)
	requireNoError(t, store.SaveSession(&session))
	prior := resumeOriginClaudePriorSnapshot()
	projection, err := transcript.MaterializedSessionFromCanonical(id, &prior)
	requireNoError(t, err)
	requireNoError(t, store.SaveMaterializedSession(&projection))

	wakes := []core.ScheduledWake{{ID: "daily", Cron: "0 9 * * *", Prompt: "check", NextFireAtMs: 1234, Recurring: true}}
	quota := core.CanonicalQuotaInput{Pending: []json.RawMessage{json.RawMessage(`{"type":"text","text":"prior input"}`)}}
	schedules := core.CanonicalMailbox{ScheduledWakes: wakes}
	input := core.CanonicalMailbox{QuotaInput: quota}
	both := core.CanonicalMailbox{ScheduledWakes: wakes, QuotaInput: quota}
	archive := func(mailbox core.CanonicalMailbox) parentRecoveryCopy {
		snapshot := prior
		snapshot.Mailbox = &mailbox
		return parentRecoveryCopy{archived: &snapshot}
	}
	fields := func(mailbox core.CanonicalMailbox) parentRecoveryCopy {
		return parentRecoveryCopy{fields: &core.SyncWorkerFields{
			Ordinal: prior.EventFrontier, Mailbox: core.CheckpointMailboxRead{Mailbox: mailbox},
		}}
	}
	older, diverged, olderFields := archive(both), archive(both), fields(both)
	older.archived.EventFrontier--
	diverged.archived.EventFrontierDigest = strings.Repeat("b", 64)
	olderFields.fields.Ordinal--
	const restore, discard = checkpoint.QueueRestorePolicyRestore, checkpoint.QueueRestorePolicyDiscard
	for _, tc := range []struct {
		name    string
		copy    parentRecoveryCopy
		restart parentRestartContext
		queue   checkpoint.QueueRestorePolicy
		want    *core.CanonicalMailbox
	}{
		{"archive handoff", archive(both), parentRestartHandoff, restore, &both},
		{"fields handoff", fields(both), parentRestartHandoff, discard, &both},
		{"archive native", archive(both), parentRestartNative, discard, &schedules},
		{"fields native", fields(both), parentRestartNative, restore, &schedules},
		{"schedules alone", archive(schedules), parentRestartHandoff, discard, &schedules},
		{"quota alone", fields(input), parentRestartHandoff, restore, &input},
		{"older archive", older, parentRestartHandoff, restore, nil},
		{"different digest", diverged, parentRestartHandoff, discard, nil},
		{"older fields", olderFields, parentRestartHandoff, restore, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := currentParentProjection(id, tc.copy, tc.restart, tc.queue)
			requireNoError(t, err)
			seed, err := checkpoint.RelaySeedForRestore(&got, core.HarnessKindCodex, tc.restart == parentRestartNative, tc.queue)
			requireNoError(t, err)
			if !reflect.DeepEqual(seed.Mailbox, tc.want) {
				t.Fatalf("seed mailbox = %+v, want %+v", seed.Mailbox, tc.want)
			}
		})
	}
}

func TestRetainedRunningContainerPreflightWithPartialMirror(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	id := preflightSessionID
	archive := WriteNetworkCheckpointArchive(t.TempDir(), id, 0)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	c := retainedMissingContainerController(t, id, func(session *core.SessionRecord) {
		session.ProjectDirectory = nil
		session.Checkpoint = &archive
	})
	c.Config.Bundles["project"] = store.LocalBundle("/project")
	publishTestGeneration(t, id, 1, "partial", mustMarshalManifest(t, &checkpoint.Manifest{
		Files: append(MirrorGitParts(id, nil), mirrorConversationFile(t, id)), Trigger: "test", Git: core.GitCaptureCaptured{},
	}))

	executor := missingContainerExecutor()
	ctx := t.Context()
	preview, err := c.PreflightResumeRepositorySourcesWithToken(ctx, id, nil, "podman", nil, executor)
	requireNoError(t, err)
	receipt := preflightReady(t, preview)
	accepted := false
	err = store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
		_, err := c.ResumeSessionControlledWithRepositoryPreflightAndAdmission(ctx, id, "codex", "podman",
			store.SessionResumeOptions{}, &receipt, executor, func() { accepted = true })
		return err
	})
	if !accepted {
		t.Fatalf("retained container preflight %q refused at admission: %v", receipt.CheckpointSha256, err)
	}
	if receipt.CheckpointSha256 != "" {
		t.Fatalf("retained container preflight pinned a repository source: %q", receipt.CheckpointSha256)
	}
}
