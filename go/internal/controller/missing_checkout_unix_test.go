//go:build !windows

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: #2416: a cancelled Suspend repeatedly restarted the harness in a deleted checkout.
func TestCancelSuspendMissingCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	for _, source := range []string{"running", "parked", "managed", "archive", "subdirectory", "recorded", "pinned", "receipt"} {
		t.Run(source, func(t *testing.T) {
			id := "missing-" + source
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			path := filepath.Join(dir, "removed")
			record := ctl.State.Sessions.IndexMut(id)
			record.ProjectDirectory = &path
			var edit string
			switch source {
			case "managed", "archive":
				path = filepath.Join(dir, ".mj", "clones", id)
				attachLocalManagedClone(record, path, dir)
				if source == "archive" {
					record.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar", Sha256: strings.Repeat("a", 64), CreatedAt: record.CreatedAt}
				}
			case "subdirectory":
				origin, checkout := initManagedCloneWithOrigin(t, dir, id)
				attachLocalManagedClone(record, checkout, origin)
				record.ManagedWorktree.SourceProjectDirectory = filepath.Join(origin, "removed")
				path = filepath.Join(checkout, "removed")
				record.ProjectDirectory = &path
				edit = filepath.Join(checkout, "README.md")
				requireNoError(t, os.WriteFile(edit, []byte("unsaved"), 0600))
			}
			PersistControllerFixture(&ctl)
			var cancelled atomic.Bool
			executor := core.NewCancellableProcessExecutor(&cancelled)
			attempt, err := originDeltaSuspendLoad(&ctl, id, executor)
			requireNoError(t, err)
			requireNoError(t, attempt.accept(executor, source == "parked" || source == "managed", true))
			consent := core.SuspendConsent{}
			requireNoError(t, store.SaveSuspensionIntent(ctl.State.Sessions.Index(id), nil, &consent))
			const failure = "could not flush the relay journal"
			switch source {
			case "receipt", "archive", "subdirectory":
				message := failure
				requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: attempt.operation, Error: &message}))
			case "parked", "managed", "recorded", "pinned":
				reason := "old cancellation"
				requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRestart, core.SuspendReceipt{Operation: attempt.operation, Error: &reason}))
				if source == "pinned" {
					_, err = store.PublishTestGeneration(id, 1, 0, "first", "{}", false)
					requireNoError(t, err)
					requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
				}
			default:
				cancelled.Store(true)
			}
			admission := store.SessionAdmission(id)
			recoverClose := func() error {
				_, err := ctl.RecoverInterruptedCloseManaged(ctx, &admission, id, executor, &manager.Control, &consent, func(context.Context) error { return errors.New("unexpected teardown") }, SuspendSettlementSuspend)
				return err
			}
			err = recoverClose()
			cancelled.Store(false)
			if err == nil {
				t.Fatal("cancelled close succeeded")
			}
			if source == "parked" {
				lifecycleCRequireDurableState(t, id, core.SessionStateParked, err.Error())
			} else {
				record := lifecycleCRequireDurableState(t, id, core.SessionStateError, err.Error())
				if edit != "" {
					if got, err := os.ReadFile(edit); err != nil || string(got) != "unsaved" {
						t.Fatalf("lost edit beside missing subdirectory: %q, %v", got, err)
					}
				}
				if source == "pinned" || source == "recorded" {
					if record.LastCheckpointError == nil || !strings.Contains(*record.LastCheckpointError, "old cancellation") {
						t.Fatalf("lost cancellation: %v", err)
					}
				}
				if source == "receipt" {
					if detail := record.LastCheckpointError; detail == nil || !strings.Contains(*detail, failure) || !strings.Contains(*detail, path) {
						t.Fatalf("missing worker failure or path in %v: %v", detail, err)
					}
				}
				if record.ManagedWorktree != nil {
					if !strings.Contains(err.Error(), "workspace") || !strings.Contains(err.Error(), "--history-only") || strings.Contains(err.Error(), "mj resume --session "+id) != (source == "archive") {
						t.Fatalf("wrong advice for %s: %v", source, err)
					}
				}
				refusal, ok := core.RefusalOf(err)
				if !ok || !strings.Contains(refusal.Error(), path) || record.LastError == nil || !strings.Contains(*record.LastError, path) {
					t.Fatalf("failure=%v, last error=%v", err, record.LastError)
				}
			}
			for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRestart, core.WorkerSuspendReceipt, core.WorkerLaunchStateFile} {
				lifecycleCRequireAbsent(t, filepath.Join(root, name), name)
			}
			if err := recoverClose(); err == nil || !strings.Contains(err.Error(), "no interrupted close") {
				t.Fatalf("second recovery: %v", err)
			}
			lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerLaunchStateFile), "worker restart")
			if source == "receipt" {
				// Restore the stale files a failed cleanup would leave behind.
				requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, attempt.captureScope()))
				message := failure
				requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: attempt.operation, Error: &message}))
				requireNoError(t, attempt.recordRestart(errors.New(failure), executor))
				retry, err := originDeltaSuspendLoad(&ctl, id, executor)
				requireNoError(t, err)
				requireNoError(t, retry.accept(executor, false, true))
				_, present, err := retry.receipt(executor)
				requireNoError(t, err)
				if retry.operation == attempt.operation || retry.restart != nil || present {
					t.Fatal("retry reused the failed stop")
				}
			}
		})
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}

func TestSuspendMissingCheckoutPriorGit(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "attached"
	source := CommittedRepository(t)
	ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	session.ProjectDirectory = &source
	PersistControllerFixture(&ctl)
	mirror := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.MkdirAll(mirror, 0700))
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(mirror, "pack"), ctlStr("https://example.invalid/project.git"), nil)
	requireNoError(t, err)
	requireNoError(t, os.RemoveAll(source))
	metadata, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	fields, file := lifecycleBFieldsFile(t)
	requireNoError(t, os.WriteFile(filepath.Join(mirror, file.Storage), fields, 0600))
	files := []checkpoint.ManifestFile{file}
	for name, data := range map[string][]byte{"metadata.json": metadata, "checkout.json": []byte("{}")} {
		requireNoError(t, os.WriteFile(filepath.Join(mirror, name), data, 0600))
		part := unhashedManifestFile("git/"+name, name, len(data))
		digest := sha256.Sum256(data)
		part.Sha256 = ctlStr(core.LowerHex(digest[:]))
		files = append(files, part)
	}
	ordinal := uint64(1)
	manifest := checkpoint.Manifest{Files: files, PrimaryRepository: ctlStr(HostCheckoutRepository), RepositoriesCovered: []string{HostCheckoutRepository}, Git: core.GitCaptureCaptured{}, GitOrdinal: &ordinal, GitOrdinals: map[string]uint64{}, RetainedCheckouts: map[string]string{}, GitNotices: []string{}, Trigger: "test"}
	empty := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&empty))
	repos := []core.SyncRepository{{ID: HostCheckoutRepository, Primary: true}}
	manager := sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}
	slot := manager.SessionGate.ProjectMemorySyncSlot(id)
	// Resume would prefer a new conversation-only copy to the older archive.
	checkArchive := func(t *testing.T) {
		t.Helper()
		record := ctl.State.Sessions.IndexMut(id)
		record.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar"}
		defer func() { record.Checkpoint = nil }()
		prior, err := ctl.loadSuspendPriorGit(id, source, repos, core.ProcessExecutor{})
		if prior != nil || err == nil || !strings.Contains(err.Error(), "--history-only") || !strings.Contains(err.Error(), "earlier checkpoint") || strings.Contains(err.Error(), "source repository") {
			t.Fatalf("want refusal preserving the older archive, got %v, %v", prior, err)
		}
	}
	t.Run("older archive and no mirror", checkArchive)
	// An ordinary sync already past its last cancellation point can still
	// publish. Exercise both an empty inventory and a prior Git generation.
	for index, name := range []string{"first publish", "next publish"} {
		t.Run(name, func(t *testing.T) {
			guard, turn, ok := slot.StartTurn()
			if !ok {
				t.Fatal("ordinary sync could not start")
			}
			defer guard.Release()
			done := make(chan struct{})
			var choice sessionruntime.FinalSyncSelection
			var selectErr error
			go func() {
				defer close(done)
				choice, selectErr = ctl.selectSuspendGit(t.Context(), &manager, id, source, repos, core.ProcessExecutor{})
			}()
			select {
			case <-turn.Done():
			case <-done:
				t.Errorf("selected Git while a publish was still pending: %v", selectErr)
			}
			next := manifest
			if index > 0 {
				next.GitCaptureTimes = &map[string]string{HostCheckoutRepository: "2026-01-01T00:00:00Z"}
			}
			publishTestGeneration(t, id, int64(index+1), name, mustMarshalManifest(t, &next))
			guard.Release()
			<-done
			defer choice.Exclusion.Release()
			requireNoError(t, selectErr)
			if choice.Prior == nil || choice.Prior.Oldest.IsZero() != (index == 0) {
				t.Fatal("did not select the completed publication")
			}
			if extra, _, ok := slot.StartTurn(); ok {
				extra.Release()
				t.Fatal("ordinary sync started before final sync was queued")
			}
		})
	}
	t.Run("cancel waiting for publication", func(t *testing.T) {
		guard, turn, ok := slot.StartTurn()
		if !ok {
			t.Fatal("could not start ordinary sync")
		}
		defer guard.Release()
		var cancel atomic.Bool
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go func() {
			select {
			case <-turn.Done():
				cancel.Store(true)
			case <-ctx.Done():
			}
		}()
		choice, err := ctl.selectSuspendGit(ctx, &manager, id, source, repos, core.NewCancellableProcessExecutor(&cancel))
		defer choice.Exclusion.Release()
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("expected cancellation while waiting, got %v", err)
		}
	})
	checkRefusal := func(t *testing.T) error {
		t.Helper()
		prior, err := ctl.loadSuspendPriorGit(id, source, repos, core.ProcessExecutor{})
		if prior != nil || err == nil || !strings.Contains(err.Error(), "--history-only") {
			t.Fatalf("want refusal preserving saved Git, got %v, %v", prior, err)
		}
		cause := err
		record, err := store.LoadPublishedGeneration(id)
		requireNoError(t, err)
		if record == nil || record.Generation != 2 {
			t.Fatalf("replaced published generation: %v", record)
		}

		for _, f := range manifest.Files {
			if _, err := os.Stat(filepath.Join(mirror, f.Storage)); err != nil {
				t.Fatal(err)
			}
		}
		return cause
	}
	t.Run("damaged", func(t *testing.T) {
		path := filepath.Join(mirror, "metadata.json")
		requireNoError(t, os.WriteFile(path, []byte("bad"), 0600))
		if cause := checkRefusal(t); !strings.Contains(alternateErrorText(cause), "verify published mirror files") {
			t.Fatal(cause)
		}
		requireNoError(t, os.WriteFile(path, metadata, 0600))
	})
	t.Run("unreadable manifest", func(t *testing.T) {
		path := filepath.Join(mirror, "next publish", "manifest.json")
		data, err := os.ReadFile(path)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(path, []byte("{}"), 0600))
		if cause := checkRefusal(t); !strings.Contains(alternateErrorText(cause), "mirror manifest SHA-256 mismatch") {
			t.Fatal(cause)
		}
		requireNoError(t, os.WriteFile(path, data, 0600))
	})
	t.Run("retained only", func(t *testing.T) {
		manifest.Files = []checkpoint.ManifestFile{file}
		manifest.RetainedCheckouts[HostCheckoutRepository] = source
		manifest.GitOrdinal = nil
		publishTestGeneration(t, id, 3, "three", mustMarshalManifest(t, &manifest))
		prior, err := ctl.loadSuspendPriorGit(id, source, repos, &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			t.Fatalf("checked retained source: %s", cmd.Purpose)
			return core.CommandOutput{}, nil
		}})
		if prior != nil || err != nil {
			t.Fatalf("retained only: %v, %v", prior, err)
		}
		checkArchive(t)
	})
}

func TestSuspendMissingCheckoutRollbackHandoff(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "rollback-handoff"
	ctl, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	session.ProjectDirectory = ctlStr(filepath.Join(root, "missing"))
	PersistControllerFixture(&ctl)
	attempt, err := originDeltaSuspendLoad(&ctl, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, false, true))
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
	_, err = store.PublishTestGeneration(id, 1, 0, "one", "{}", false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
	admission := store.SessionAdmission(id)
	yielded, probed, settled := false, false, false
	handoff := errors.New("handoff during settle")
	executor := &checkpointTestsExecutor{
		beginResumable: func() error {
			if yielded {
				t.Fatal("nested yield")
			}
			yielded = true
			return nil
		},
		endResumable: func(label string) error {
			yielded = false
			if label == "settle stopped worker" {
				settled = true
				return handoff
			}
			return nil
		},
		execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose == "probe retained environment directory" {
				probed = true
				if !yielded {
					t.Error("rollback probe held admission")
				}
			}
			return core.ProcessExecutor{}.Execute(cmd)
		},
	}
	_, err = store.RunAdmitted(t.Context(), &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, ctl.restartAfterRefusedOriginDelta(ctx, &admission, id, executor, nil, &attempt, session, errors.New("capture failed"))
	})
	if !errors.Is(err, handoff) || !probed || !settled || yielded {
		t.Fatalf("rollback did not yield and hand off: %v", err)
	}
	restart, ok, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendRestart)
	if err != nil || !ok || restart.Error == nil || *restart.Error != "capture failed" {
		t.Fatalf("lost rollback: %v, %v", restart, err)
	}
}

func TestResumeMissingCheckoutDanglingLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link")
	requireNoError(t, os.Symlink("absent", path))
	var ctl Controller
	if ctl.resumeDirectoryMissing(&core.SessionRecord{}, "local", core.TargetTemplateLocalBare{}, path, core.ProcessExecutor{}) {
		t.Fatal("Resume would advise recreating a directory over an existing link")
	}
}

func TestRecoverMoveMissingCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	for _, kind := range []string{"attached", "managed", "archive", "probe", "parked-managed", "parked-attached"} {
		t.Run(kind, func(t *testing.T) {
			id := "move-" + kind
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			path := filepath.Join(dir, "removed")
			record := ctl.State.Sessions.IndexMut(id)
			record.ProjectDirectory = &path
			advice := "Recreate the directory"
			if strings.HasSuffix(kind, "managed") || kind == "archive" {
				path = filepath.Join(dir, ".mj", "clones", id)
				attachLocalManagedClone(record, path, dir)
				advice = "--history-only"
				if kind == "archive" {
					record.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar", Sha256: strings.Repeat("a", 64), CreatedAt: record.CreatedAt}
					advice = "mj resume --session " + id
				}
			}
			requireNoError(t, os.MkdirAll(path, 0700))
			PersistControllerFixture(&ctl)
			executor := &noticeRecorder{}
			attempt, err := originDeltaSuspendLoad(&ctl, id, executor)
			requireNoError(t, err)
			requireNoError(t, attempt.accept(executor, strings.HasPrefix(kind, "parked"), false))
			requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
				Operation:     attempt.operation,
				Worker:        core.WorkerIdentity{Pid: 999_999_999, Start: 1},
				Checkout:      attempt.checkout,
				ChildSessions: attempt.childSessions,
			}))
			op := SourceRecoveryOperation(record)
			op.OperationID = id
			if kind == "parked-attached" {
				op.Error = ctlStr("capture failed")
			}
			requireNoError(t, store.SaveMoveOperation(&op))
			requireNoError(t, os.Remove(path))
			if kind == "probe" {
				requireNoError(t, os.Symlink(path, path))
			}
			for pass := 1; pass <= 2; pass++ {
				executor.notices = nil
				admission := store.SessionAdmission(id)
				out, err := ctl.RecoverMoveManagedControlled(ctx, &admission, op, executor, &manager.Control, LifecycleWorker{})
				requireNoError(t, err)
				saved, err := store.LoadMoveOperation(id)
				requireNoError(t, err)
				op = *saved
				session, err := store.LoadSessionRecord(id)
				requireNoError(t, err)
				restarted := strings.Contains(strings.Join(executor.notices, " "), "Restarting the source")
				generation, err := store.LoadSuspendGeneration(id)
				requireNoError(t, err)
				awaiting := core.MoveAwaitsSourceStopReconciliation(op.InPlace, op.Phase, op.QueueAdmissionStarted, session.State, op.RecoverySession != nil, op.CheckpointRetained(), generation != nil)
				t.Logf("pass %d outcome=%s phase=%v state=%v notices=%v", pass, out.Outcome, op.Phase, session.State, executor.notices)
				if kind == "probe" {
					if !awaiting || !restarted || out.Outcome != "interrupted" || session.State != core.SessionStateClosing || op.Phase != core.MovePhaseCapturing {
						t.Fatal("probe failure must leave restart pending")
					}
					continue
				}
				want := core.SessionStateError
				if kind == "parked-attached" {
					want = core.SessionStateParked
				}
				if awaiting || restarted || op.Phase != core.MovePhaseFailed || session.State != want {
					t.Error("did not settle missing checkout")
				}
				if pass == 1 && !awaiting {
					if out.Outcome != "failed" {
						t.Error("expected failed Move")
					}
					if want == core.SessionStateError {
						if msg := session.LastError; msg == nil || !strings.Contains(*msg, path) || !strings.Contains(*msg, advice) {
							t.Errorf("expected missing path and %q in LastError", advice)
						}
					}
					for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerLaunchStateFile} {
						lifecycleCRequireAbsent(t, filepath.Join(root, name), name)
					}
				}
			}
		})
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}

// Releasing a Move's source drops what the Move captured, which may be the
// only copy of a deleted directory.
func TestRestartMoveSourceMissingCheckoutKeepsCapture(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	for _, held := range []string{"recovery session", "checkpoint", "snapshot", "generation"} {
		t.Run(held, func(t *testing.T) {
			id := "sealed-" + strings.ReplaceAll(held, " ", "-")
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			record := ctl.State.Sessions.IndexMut(id)
			path := filepath.Join(dir, ".mj", "clones", id)
			attachLocalManagedClone(record, path, dir)
			requireNoError(t, os.MkdirAll(path, 0700))
			PersistControllerFixture(&ctl)
			executor := &noticeRecorder{}
			attempt, err := originDeltaSuspendLoad(&ctl, id, executor)
			requireNoError(t, err)
			requireNoError(t, attempt.accept(executor, false, false))
			requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
				Operation:     attempt.operation,
				Worker:        core.WorkerIdentity{Pid: 999_999_999, Start: 1},
				Checkout:      attempt.checkout,
				ChildSessions: attempt.childSessions,
			}))
			op := SourceRecoveryOperation(record)
			op.OperationID = id
			switch held {
			case "recovery session":
				previous := core.DeepClone(*record)
				op.RecoverySession = &previous
			case "checkpoint":
				op.Checkpoint = &core.CheckpointMetadata{ArchivePath: filepath.Join(dir, "move.tar"), Sha256: strings.Repeat("b", 64), CreatedAt: record.CreatedAt}
			case "snapshot":
				op.SourceSnapshot = &core.MoveSourceSnapshot{ArchivePath: filepath.Join(dir, "source.tar"), Sha256: strings.Repeat("c", 64)}
			case "generation":
				_, err = store.PublishTestGeneration(id, 1, 0, "first", "{}", false)
				requireNoError(t, err)
				requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
			}
			requireNoError(t, store.SaveMoveOperation(&op))
			requireNoError(t, os.Remove(path))
			before := core.DeepClone(op)
			previous := *ctl.State.Sessions.Index(id)
			admission := store.SessionAdmission(id)
			_, err = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (bool, error) {
				return ctl.restartRetainedMoveSource(ctx, &admission, &op, &previous, executor)
			})
			if errors.Is(err, errMoveSourceCheckoutMissing) {
				t.Fatalf("settled a Move that holds a capture: %v", err)
			}
			if (op.RecoverySession == nil) != (before.RecoverySession == nil) || (op.Checkpoint == nil) != (before.Checkpoint == nil) || (op.SourceSnapshot == nil) != (before.SourceSnapshot == nil) {
				t.Fatal("restart dropped the Move's capture")
			}
			generation, err := store.LoadSuspendGeneration(id)
			requireNoError(t, err)
			if (generation == nil) != (held != "generation") {
				t.Fatalf("generation changed: %v", generation)
			}
		})
	}
}
