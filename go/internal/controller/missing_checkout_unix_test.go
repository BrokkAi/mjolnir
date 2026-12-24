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
	for _, source := range []string{"running", "parked", "recorded", "pinned", "receipt"} {
		t.Run(source, func(t *testing.T) {
			id := "missing-" + source
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			path := filepath.Join(dir, "removed")
			ctl.State.Sessions.IndexMut(id).ProjectDirectory = &path
			PersistControllerFixture(&ctl)
			var cancelled atomic.Bool
			executor := core.NewCancellableProcessExecutor(&cancelled)
			attempt, err := originDeltaSuspendLoad(&ctl, id, executor)
			requireNoError(t, err)
			requireNoError(t, attempt.accept(executor, source == "parked", true))
			consent := core.SuspendConsent{}
			requireNoError(t, store.SaveSuspensionIntent(ctl.State.Sessions.Index(id), nil, &consent))
			const failure = "could not flush the relay journal"
			switch source {
			case "receipt":
				message := failure
				requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: attempt.operation, Error: &message}))
			case "parked", "recorded", "pinned":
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
	const id = "legacy-base"
	source := CommittedRepository(t)
	ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	attachLocalManagedClone(session, filepath.Join(source, ".mj", "clones", id), source)
	session.ManagedWorktree.BaseCommit = nil
	PersistControllerFixture(&ctl)
	mirror := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.MkdirAll(mirror, 0700))
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(mirror, "pack"), &source, nil)
	requireNoError(t, err)
	snapshot.Metadata.Prerequisites = []string{store.TestGit(source, []string{"rev-parse", "HEAD"})}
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
	checkRefusal := func(t *testing.T, executor core.CommandExecutor) error {
		t.Helper()
		prior, err := ctl.loadSuspendPriorGit(id, source, repos, executor)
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
	t.Run("transport", func(t *testing.T) {
		executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose != "check local checkpoint source" {
				t.Fatalf("unexpected command: %s", cmd.Purpose)
			}
			return core.CommandOutput{Status: 255}, nil
		}}
		cause := checkRefusal(t, executor)
		attempt, err := originDeltaSuspendLoad(&ctl, id, core.ProcessExecutor{})
		requireNoError(t, err)
		requireNoError(t, attempt.accept(core.ProcessExecutor{}, false, true))
		admission := store.SessionAdmission(id)
		_, err = store.RunAdmitted(t.Context(), &admission, id, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, ctl.restartAfterRefusedOriginDelta(ctx, &admission, id, core.ProcessExecutor{}, nil, &attempt, session, cause)
		})
		if err == nil {
			t.Fatal("transport failure completed Suspend")
		}
		record := lifecycleCRequireDurableState(t, id, core.SessionStateError, err.Error())
		if record.LastCheckpointError == nil || !strings.Contains(*record.LastCheckpointError, "checkpoint source") {
			t.Fatalf("lost source error: %v", err)
		}
		// Suspending again would fail the same way while the source is gone.
		if record.LastError == nil || !strings.Contains(*record.LastError, source) || !strings.Contains(*record.LastError, "--history-only") || !strings.Contains(*record.LastError, "still saved") {
			t.Fatalf("no way to finish: %v", record.LastError)
		}
	})
	t.Run("source repaired without a base or reflog", func(t *testing.T) {
		live, err := ctl.LiveSyncRepositories(id, core.ProcessExecutor{})
		requireNoError(t, err)
		prior, err := ctl.loadSuspendPriorGit(id, source, live, core.ProcessExecutor{})
		requireNoError(t, err)
		if prior == nil {
			t.Fatal("lost prior capture")
		}
	})
	t.Run("missing object", func(t *testing.T) {
		cause := checkRefusal(t, &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose == "check local checkpoint objects" {
				return core.CommandOutput{Stdout: []byte(snapshot.Metadata.Prerequisites[0] + " missing\n")}, nil
			}
			return core.ProcessExecutor{}.Execute(cmd)
		}})
		if !strings.Contains(alternateErrorText(cause), "missing required Git objects") {
			t.Fatal(cause)
		}
	})
	t.Run("damaged", func(t *testing.T) {
		path := filepath.Join(mirror, "metadata.json")
		requireNoError(t, os.WriteFile(path, []byte("bad"), 0600))
		if cause := checkRefusal(t, core.ProcessExecutor{}); !strings.Contains(alternateErrorText(cause), "verify published mirror files") {
			t.Fatal(cause)
		}
		requireNoError(t, os.WriteFile(path, metadata, 0600))
	})
	t.Run("unreadable manifest", func(t *testing.T) {
		path := filepath.Join(mirror, "next publish", "manifest.json")
		data, err := os.ReadFile(path)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(path, []byte("{}"), 0600))
		if cause := checkRefusal(t, core.ProcessExecutor{}); !strings.Contains(alternateErrorText(cause), "mirror manifest SHA-256 mismatch") {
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

func TestSuspendMissingCheckoutSubdirectory(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	const id = "nested"
	ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	origin, checkout := initManagedCloneWithOrigin(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	attachLocalManagedClone(session, checkout, origin)
	path := filepath.Join(checkout, "deleted")
	session.ProjectDirectory = &path
	session.State = core.SessionStateRunning
	ctl.State.EnvironmentOwners.Insert(id, id)
	edit := filepath.Join(checkout, "README.md")
	requireNoError(t, os.WriteFile(edit, []byte("keep"), 0600))
	_, err := ctl.checkOriginDeltaPreflight(id, &core.SuspendConsent{}, nil, nil, core.ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "--history-only") {
		t.Fatalf("did not protect surviving checkout: %v", err)
	}
	if data, err := os.ReadFile(edit); err != nil || string(data) != "keep" {
		t.Fatalf("lost edit: %q, %v", data, err)
	}
	_, err = ctl.checkOriginDeltaPreflight(id, &core.SuspendConsent{HistoryOnly: true}, nil, nil, core.ProcessExecutor{})
	requireNoError(t, err)
}
