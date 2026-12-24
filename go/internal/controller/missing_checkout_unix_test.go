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
				if source == "recorded" {
					// A failed rollback must not erase the cancellation before handoff.
					requireNoError(t, attempt.recordRestart(errors.New("rollback interrupted"), executor))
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
				restart, present, err := retry.restartAndReceipt(executor, true)
				requireNoError(t, err)
				if retry.operation == attempt.operation || restart != nil || present != nil {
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
	publishTestGeneration(t, id, 1, "one", mustMarshalManifest(t, &manifest))
	repos := []core.SyncRepository{{ID: HostCheckoutRepository, Primary: true}}
	t.Run("transport", func(t *testing.T) {
		executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose != "check local checkpoint source" {
				t.Fatalf("unexpected command: %s", cmd.Purpose)
			}
			return core.CommandOutput{Status: 255}, nil
		}}
		_, cause := ctl.loadSuspendPriorGit(id, source, repos, executor)
		if cause == nil {
			t.Fatal("transport failure discarded earlier Git")
		}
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
		if record.LastCheckpointError == nil || !strings.Contains(*record.LastCheckpointError, cause.Error()) {
			t.Fatalf("lost source error: %v", err)
		}
		// Suspending again would fail the same way while the source is gone.
		if record.LastError == nil || !strings.Contains(*record.LastError, source) || !strings.Contains(*record.LastError, "--history-only") {
			t.Fatalf("no way to finish: %v", record.LastError)
		}
	})
	t.Run("no base or reflog", func(t *testing.T) {
		live, err := ctl.LiveSyncRepositories(id, core.ProcessExecutor{})
		requireNoError(t, err)
		prior, err := ctl.loadSuspendPriorGit(id, source, live, core.ProcessExecutor{})
		requireNoError(t, err)
		if prior == nil {
			t.Fatal("lost prior capture")
		}
	})
	requireNoError(t, os.Remove(filepath.Join(mirror, "metadata.json")))
	if prior, err := ctl.loadSuspendPriorGit(id, source, repos, core.ProcessExecutor{}); prior != nil || err != nil {
		t.Fatalf("damaged capture: %v, %v", prior, err)
	}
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
