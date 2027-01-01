//go:build !windows

package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
	logs := captureSessionLog(t)
	for _, source := range []string{"running", "parked", "managed", "close", "stop", "explicit", "child", "archive", "subdirectory", "recorded", "pinned", "receipt"} {
		t.Run(source, func(t *testing.T) {
			logs.reset()
			id := "missing-" + source
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			path := filepath.Join(dir, "removed")
			record := ctl.State.Sessions.IndexMut(id)
			record.ProjectDirectory = &path
			var edit string
			switch source {
			case "managed", "archive", "close", "stop", "explicit", "child":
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
			settlement := SuspendSettlementSuspend
			switch source {
			case "close", "child":
				settlement = SuspendSettlementPermanentClose
			case "stop":
				settlement = SuspendSettlementTemporaryStop
			}
			requireNoError(t, store.SaveSuspensionIntentWithOrigins(ctl.State.Sessions.Index(id), nil, &consent, nil, false, nil, settlement.CloseKind()))
			const failure = "could not flush the relay journal"
			switch source {
			case "receipt", "archive", "subdirectory", "close", "stop", "explicit", "child":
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
				before := func(context.Context) error { return errors.New("unexpected teardown") }
				if source == "explicit" || source == "child" {
					_, err := ctl.RecoverInterruptedCloseManagedReserved(ctx, &admission, id, executor, &manager.Control, &consent, before, settlement, CheckpointRetryWithoutCheckpoint, nil)
					return err
				}
				_, err := ctl.RecoverInterruptedCloseManaged(ctx, &admission, id, executor, &manager.Control, &consent, before, settlement)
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
					if detail := record.LastCheckpointError; detail == nil || !strings.Contains(*detail, failure) || strings.Contains(*detail, path) {
						t.Fatalf("missing worker failure, or the path, in %v: %v", detail, err)
					}
				}
				// The refusal and what is stored of it reach every client, so
				// they name no path. A refusal that points to `mj trace` logs
				// the path once in a line the trace shows.
				refusal, ok := core.RefusalOf(err)
				if !ok || strings.Contains(refusal.Error(), path) || record.LastError == nil || strings.Contains(*record.LastError, path) || strings.Contains(alternateErrorText(err), path) {
					t.Fatalf("failure=%v, last error=%v", err, record.LastError)
				}
				for _, advice := range []string{err.Error(), *record.LastError} {
					if source == "explicit" || source == "child" {
						if !strings.Contains(advice, "workspace") || !strings.Contains(advice, "--history-only") {
							t.Fatalf("missing Suspend retry: %s", advice)
						}
					} else {
						requireRepairAdvice(t, advice)
					}
					if record.ManagedWorktree != nil && strings.Contains(advice, "mj resume --session "+id) != (source == "archive") {
						t.Fatalf("wrong advice for %s: %s", source, advice)
					}
				}
				pointed := source != "archive"
				if trace := core.MjCommand("trace --session " + id); strings.Contains(refusal.Error(), trace) != pointed {
					t.Fatalf("wrong pointer to %s: %v", trace, refusal)
				}
				if want, got := map[bool]int{true: 1, false: 0}[pointed], logs.traced(id, path); got != want {
					t.Fatalf("%d session log lines name %s, want %d:\n%s", got, path, want, logs.text())
				}
				// Recreating an attached directory lets the same Suspend go
				// ahead, so that refusal leaves the retry advice to the
				// caller. A lost managed checkout's refusal names each way
				// on and is final.
				if code, _ := refusal.Code(); (code == core.SuspendBlockerMissingManagedCheckout) != (record.ManagedWorktree != nil) {
					t.Fatalf("unexpected refusal code %q for %s", code, source)
				}
				if refusal.IsFinal() != (record.ManagedWorktree != nil) {
					t.Fatalf("finality %v for %s: %v", refusal.IsFinal(), source, refusal)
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

func attachedGitManifest(t *testing.T, id, source string, origin *string) (checkpoint.Manifest, string, []byte, checkpoint.ManifestFile) {
	t.Helper()
	mirror := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.MkdirAll(mirror, 0700))
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(mirror, "pack"), origin, nil)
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
	return manifest, mirror, metadata, file
}

// #2480: the same local origin is usable only when the attached files stay put.
func TestSuspendAttachedLocalOrigin(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "attached-local"
	dir := t.TempDir()
	origin, checkout := initManagedCloneWithOrigin(t, dir, id)
	lifecycleBGit(t, checkout, nil, "remote", "set-url", "origin", "file://"+origin)
	ctl, _ := interruptedLocalSuspendFixture(t, dir, id)
	ctl.State.Sessions.IndexMut(id).ProjectDirectory = &checkout
	archive := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	ctl.State.Sessions.IndexMut(id).Checkpoint = &archive
	PersistControllerFixture(&ctl)
	manifest, _, _, _ := attachedGitManifest(t, id, checkout, nil)
	publishTestGeneration(t, id, 1, "first", mustMarshalManifest(t, &manifest))
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	executor := core.ProcessExecutor{}
	verdict, err := ctl.verifySuspendGeneration(id, 1, executor)
	requireNoError(t, err)
	if verdict.retires() {
		t.Fatal("a seal with a local origin must keep the archive")
	}
	mirror, err := store.LoadPublishedGeneration(id)
	requireNoError(t, err)
	config := ResumeCompatibilityConfig()
	record := *ctl.State.Sessions.Index(id)
	record.TargetTemplateID = "ssh-bare"
	record.Target = core.TargetLocatorSshBare{Host: "builder"}
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])
	record.TargetRuntime = &settings
	_, err = verifyPublishedSuspendMirror(id, &record, &config, mirror, false, acceptedSuspendMirror, executor)
	requireNoError(t, err)
	record.Target = nil
	record.State = core.SessionStateStopped
	config.Profiles[record.LastProfile] = core.NewHarnessProfile(record.HarnessKind, t.TempDir())
	remote := preflightController(config, record)
	requireNoError(t, store.SaveState(&remote.State))
	preflight, err := remote.PreflightResumeRepositorySources(t.Context(), id, nil, "ssh-bare", executor)
	requireNoError(t, err)
	receipt := preflightReady(t, preflight)
	other := config.Targets["ssh-bare"].(core.TargetTemplateSshBare)
	other.SSH.Host = "other"
	remote.Config.Targets["other"] = other
	err = store.WorkerTestScopeAsync(t.Context(), id, func(ctx context.Context) error {
		_, err := remote.ResumeSessionControlledWithRepositoryPreflight(ctx, id, record.LastProfile, "other", store.SessionResumeOptions{}, &receipt, &RefusingExecutor{Value: "unexpected remote access"})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "no network remote") {
		t.Fatalf("Resume with a receipt from the original host: %v", err)
	}
	remote.Config.Targets["ssh-bare"] = other
	if _, err := remote.PreflightResumeRepositorySources(t.Context(), id, nil, "ssh-bare", executor); err == nil || !strings.Contains(err.Error(), "no network remote") {
		t.Fatalf("Resume on a different host: %v", err)
	}
	container := store.CheckpointTestSession(id)
	if _, err := verifyPublishedSuspendMirror(id, &container, &config, mirror, false, acceptedSuspendMirror, executor); err == nil || !strings.Contains(err.Error(), "no network remote") {
		t.Fatalf("Suspend before workspace teardown: %v", err)
	}
	// The seal itself succeeds and keeps the archive.
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	_, err = store.RunAdmitted(t.Context(), &admission, id, func(ctx context.Context) (bool, error) {
		guard, err := manager.Control.HoldLiveSync(ctx, id)
		if err != nil {
			return false, err
		}
		defer guard.Release()
		return ctl.destroyAfterVerifiedGeneration(ctx, id, 1, executor, SuspendSettlementSuspend, guard)
	})
	requireNoError(t, err)
	stopped, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	checkRecoveryRetirement(t, &ctl, stopped)
	if stopped.State != core.SessionStateStopped || stopped.Checkpoint == nil {
		t.Fatalf("state %v, archive %v", stopped.State, stopped.Checkpoint)
	}
	requireNoError(t, manager.Shutdown.Shutdown(t.Context()))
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
	manifest, mirror, metadata, file := attachedGitManifest(t, id, source, ctlStr("https://example.invalid/project.git"))
	requireNoError(t, os.RemoveAll(source))
	repos := []core.SyncRepository{{ID: HostCheckoutRepository, Primary: true}}
	manager := sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}
	slot := manager.SessionGate.ProjectMemorySyncSlot(id)
	logs := captureSessionLog(t)
	// Resume would prefer a new conversation-only copy to the older archive.
	checkArchive := func(t *testing.T) {
		t.Helper()
		record := ctl.State.Sessions.IndexMut(id)
		record.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar"}
		defer func() { record.Checkpoint = nil }()
		prior, err := ctl.loadSuspendPriorGit(id, &missingDirectory{path: source}, repos, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
		if prior != nil || err == nil || !strings.Contains(err.Error(), "--history-only") || !strings.Contains(err.Error(), "earlier checkpoint") || strings.Contains(err.Error(), "source repository") {
			t.Fatalf("want refusal preserving the older archive, got %v, %v", prior, err)
		}
		requireSavedGitRefusal(t, logs, id, err, source)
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
			capture := &suspendCapture{manager: &manager}
			choice := &capture.selection
			var selectErr error
			go func() {
				defer close(done)
				selectErr = capture.hold(t.Context(), core.ProcessExecutor{}, id)
				if selectErr == nil {
					choice.Prior, selectErr = ctl.loadSuspendPriorGit(id, &missingDirectory{path: source}, repos, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
				}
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
			defer capture.release()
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
		capture := &suspendCapture{manager: &manager}
		err := capture.hold(ctx, core.NewCancellableProcessExecutor(&cancel), id)
		defer capture.release()
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("expected cancellation while waiting, got %v", err)
		}
	})
	checkRefusal := func(t *testing.T) error {
		t.Helper()
		prior, err := ctl.loadSuspendPriorGit(id, &missingDirectory{path: source}, repos, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
		if prior != nil || err == nil || !strings.Contains(err.Error(), "--history-only") {
			t.Fatalf("want refusal preserving saved Git, got %v, %v", prior, err)
		}
		requireSavedGitRefusal(t, logs, id, err, source)
		cause := err
		prior, err = ctl.loadSuspendPriorGit(id, &missingDirectory{path: source}, repos, CheckpointRetryAfterRepair, core.ProcessExecutor{})
		if prior != nil || err == nil {
			t.Fatalf("want saved Git refusal, got %v, %v", prior, err)
		}
		requireRepairAdvice(t, err.Error())
		requireSavedGitRefusal(t, logs, id, err, source)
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
		logs.reset()
		prior, err := ctl.loadSuspendPriorGit(id, &missingDirectory{path: source}, repos, CheckpointRetryWithoutCheckpoint, &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			t.Fatalf("checked retained source: %s", cmd.Purpose)
			return core.CommandOutput{}, nil
		}})
		if prior != nil || err != nil {
			t.Fatalf("retained only: %v, %v", prior, err)
		}
		// Nothing was refused, so nothing points to the trace.
		if got := logs.traced(id, source); got != 0 {
			t.Fatalf("a Suspend that goes ahead logged %d refusal lines:\n%s", got, logs.text())
		}
		checkArchive(t)
	})
}

// requireSavedGitRefusal checks a refusal of Suspend that keeps saved Git
// changes. Recreating the directory lets the same Suspend go ahead, so the
// refusal is not final and leaves the retry advice to the caller. Its words
// and error chain name no path; one session log line, which `mj trace`
// shows, does.
func requireSavedGitRefusal(t *testing.T, logs *sessionLog, id string, err error, path string) {
	t.Helper()
	defer logs.reset()
	if got := logs.traced(id, path); got != 1 {
		t.Fatalf("%d session log lines name %s, want 1:\n%s", got, path, logs.text())
	}
	refusal, ok := core.RefusalOf(err)
	code, _ := refusal.Code()
	if !ok || refusal.IsFinal() || code != savedGitRefusal {
		t.Fatalf("want a non-final saved-Git refusal, got %v", err)
	}
	if strings.Contains(refusal.Error(), path) || strings.Contains(alternateErrorText(err), path) || strings.Contains(refusal.Error(), "suspend again") {
		t.Fatalf("refusal words name the path or ask to retry: %v", alternateErrorText(err))
	}
}

// A saved-Git refusal already says the working directory is missing and how
// to keep the saved changes. The rollback must publish it rather than the
// generic missing-directory refusal, whatever its finality.
func TestSuspendRollbackKeepsSavedGitRefusal(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "rollback-saved-git"
	ctl, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	session.ProjectDirectory = ctlStr(filepath.Join(root, "missing"))
	PersistControllerFixture(&ctl)
	executor := core.ProcessExecutor{}
	attempt, err := originDeltaSuspendLoad(&ctl, id, executor)
	requireNoError(t, err)
	requireNoError(t, attempt.accept(executor, false, true))
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
	saved := core.RefusalPreconditionf("saved Git refusal").WithCode(savedGitRefusal).Wrap(errors.New("mirror unreadable"))
	logs := captureSessionLog(t)
	admission := store.SessionAdmission(id)
	_, err = store.RunAdmitted(t.Context(), &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, ctl.restartAfterRefusedOriginDelta(ctx, &admission, id, executor, &suspendCapture{}, &attempt, session, saved)
	})
	refusal, ok := core.RefusalOf(err)
	if code, _ := refusal.Code(); !ok || code != savedGitRefusal {
		t.Fatalf("rollback replaced the saved-Git refusal: %v", err)
	}
	record := lifecycleCRequireDurableState(t, id, core.SessionStateError, err.Error())
	if record.LastError == nil || *record.LastError != "saved Git refusal" {
		t.Fatalf("last error = %v", record.LastError)
	}
	// Reusing the refusal builds no second one, so nothing logs the path again.
	if got := logs.traced(id, *session.ProjectDirectory); got != 0 {
		t.Fatalf("the rollback logged %d more refusal lines:\n%s", got, logs.text())
	}
}

// sessionLog holds the slog warnings a test writes. A refusal that points to
// `mj trace --session` must log the missing path once, in a line that carries
// the session's ID, which is what the trace keeps, and at a level that a log
// filter set to warnings keeps.
type sessionLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func captureSessionLog(t *testing.T) *sessionLog {
	t.Helper()
	logs := &sessionLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func (l *sessionLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *sessionLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *sessionLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Reset()
}

// traced counts the lines `mj trace --session id` would show that name path.
func (l *sessionLog) traced(id, path string) int {
	count := 0
	for _, line := range strings.Split(l.text(), "\n") {
		if strings.Contains(line, "session_id="+id+" ") && strings.Contains(line, path) {
			count++
		}
	}
	return count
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
		return struct{}{}, ctl.restartAfterRefusedOriginDelta(ctx, &admission, id, executor, &suspendCapture{}, &attempt, session, errors.New("capture failed"))
	})
	if !errors.Is(err, handoff) || !probed || !settled || yielded {
		t.Fatalf("rollback did not yield and hand off: %v", err)
	}
	requireClosingRollback(t, id, root, "capture failed")
}

func TestResumeMissingCheckoutDanglingLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link")
	requireNoError(t, os.Symlink("absent", path))
	var ctl Controller
	if ctl.resumeDirectoryMissing(&core.SessionRecord{}, "local", core.TargetTemplateLocalBare{}, path, core.ProcessExecutor{}) {
		t.Fatal("Resume would advise recreating a directory over an existing link")
	}
}

// missingMoveSourceFixture is a cross-target Move in Capturing whose source
// is closing for it, unsealed, with its working directory deleted. It
// returns the controller, the worker root, the Move, the deleted path and the
// advice its failure must give.
func missingMoveSourceFixture(t *testing.T, kind string) (Controller, string, core.MoveOperation, string, string) {
	t.Helper()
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
		advice = core.MjCommand("trace --session " + id)
		if kind == "archive" {
			record.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar", Sha256: strings.Repeat("a", 64), CreatedAt: record.CreatedAt}
			advice = "mj resume --session " + id
		}
	}
	requireNoError(t, os.MkdirAll(path, 0700))
	PersistControllerFixture(&ctl)
	executor := core.ProcessExecutor{}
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
	return ctl, root, op, path, advice
}

// recoverMissingMoveSource runs one Move recovery pass and returns its
// outcome, the saved Move and session, and whether it restarted the agent.
func recoverMissingMoveSource(t *testing.T, ctl *Controller, manager *sessionruntime.SessionManagerChannels, op core.MoveOperation, executor core.CommandExecutor, recorder *noticeRecorder) (core.MoveOutcome, core.MoveOperation, *core.SessionRecord, bool) {
	t.Helper()
	id := op.Selection.SessionID
	recorder.notices = nil
	admission := store.SessionAdmission(id)
	out, err := ctl.RecoverMoveManagedControlled(t.Context(), &admission, op, executor, &manager.Control, LifecycleWorker{})
	requireNoError(t, err)
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	session, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	restarted := strings.Contains(strings.Join(recorder.notices, " "), "Restarting the source")
	return out, *saved, session, restarted
}

// Whether the daemon's Move retry would run this Move again.
func missingMoveSourceAwaited(t *testing.T, op *core.MoveOperation, session *core.SessionRecord) bool {
	t.Helper()
	generation, err := store.LoadSuspendGeneration(op.Selection.SessionID)
	requireNoError(t, err)
	return core.MoveAwaitsSourceStopReconciliation(op.InPlace, op.Phase, op.QueueAdmissionStarted, session.State, op.RecoverySession != nil, op.CheckpointRetained(), generation != nil, op.Error != nil)
}

// A second pass is one the daemon never makes for a settled Move, so it
// checks only that the Move stays settled.
func requireMissingMoveSourceSettled(t *testing.T, pass int, op *core.MoveOperation, session *core.SessionRecord, path, advice string) {
	t.Helper()
	if op.IsActive() || op.Phase != core.MovePhaseFailed || op.RecoverySession != nil || session.State != core.SessionStateError {
		t.Fatalf("pass %d: Move %v, session %v: want a failed Move and an Error source", pass, op.Phase, session.State)
	}
	if pass > 1 {
		return
	}
	var text string
	if session.LastError != nil {
		text = *session.LastError
	}
	requireRepairAdvice(t, text)
	// The words reach every client, so they name no path.
	if strings.Contains(text, path) || !strings.Contains(text, advice) {
		t.Fatalf("last error names %s or lacks %q: %s", path, advice, text)
	}
}

func TestRecoverMoveMissingCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	requireNoError(t, err)
	for _, kind := range []string{"attached", "managed", "archive", "probe", "parked-managed", "parked-attached"} {
		t.Run(kind, func(t *testing.T) {
			ctl, root, op, path, advice := missingMoveSourceFixture(t, kind)
			executor := &noticeRecorder{}
			for pass := 1; pass <= 2; pass++ {
				out, saved, session, restarted := recoverMissingMoveSource(t, &ctl, manager, op, executor, executor)
				op = saved
				awaiting := missingMoveSourceAwaited(t, &op, session)
				if kind == "probe" {
					// A directory that cannot be inspected is not proven gone.
					if !awaiting || !restarted || out.Outcome != "interrupted" || session.State != core.SessionStateClosing || op.Phase != core.MovePhaseCapturing {
						t.Fatalf("pass %d: probe failure must leave the restart pending: %s, %v, %v", pass, out.Outcome, op.Phase, session.State)
					}
					continue
				}
				if awaiting || restarted {
					t.Fatalf("pass %d: awaiting=%v restarted=%v", pass, awaiting, restarted)
				}
				if kind == "parked-attached" {
					if session.State != core.SessionStateParked || op.Phase != core.MovePhaseFailed {
						t.Fatalf("pass %d: %v, %v", pass, session.State, op.Phase)
					}
					continue
				}
				if pass == 1 && out.Outcome != "failed" {
					t.Fatalf("outcome %s", out.Outcome)
				}
				requireMissingMoveSourceSettled(t, pass, &op, session, path, advice)
				for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerLaunchStateFile} {
					lifecycleCRequireAbsent(t, filepath.Join(root, name), name)
				}
			}
		})
	}
	requireNoError(t, manager.Shutdown.Shutdown(t.Context()))
}

// moveHandoffExecutor closes admission at one yield, as a daemon handoff
// does: at the end of the yield named `at`, or at the first yield after it
// when `next` is set.
type moveHandoffExecutor struct {
	noticeRecorder
	at       string
	next     bool
	armed    bool
	shutdown bool
}

func (e *moveHandoffExecutor) ShutdownInterrupted() bool { return e.shutdown }

func (e *moveHandoffExecutor) CancellationRequestedWithoutDeadline() bool { return e.shutdown }

func (e *moveHandoffExecutor) BeginResumableWork() error {
	if e.shutdown || e.armed {
		e.shutdown = true
		return errors.New("handoff closed admission")
	}
	return nil
}

func (e *moveHandoffExecutor) EndResumableWork(label string) error {
	if e.shutdown {
		return errors.New("handoff closed admission")
	}
	if label != e.at {
		return nil
	}
	if e.next {
		e.armed = true
		return nil
	}
	e.shutdown = true
	return errors.New("handoff closed admission")
}

// The source's Error and the failed Move are one write: a handoff before it
// leaves both for the next daemon to decide again, and one after it leaves
// only the stop's records, which the next stop replaces.
func TestRecoverMoveMissingCheckoutAcrossHandoff(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	requireNoError(t, err)
	t.Run("before the write", func(t *testing.T) {
		ctl, root, op, path, advice := missingMoveSourceFixture(t, "managed")
		handoff := &moveHandoffExecutor{at: "settle stopped worker"}
		out, saved, session, _ := recoverMissingMoveSource(t, &ctl, manager, op, handoff, &handoff.noticeRecorder)
		if out.Outcome != "interrupted" || session.State != core.SessionStateClosing || saved.Phase != core.MovePhaseCapturing || !missingMoveSourceAwaited(t, &saved, session) {
			t.Fatalf("handoff before the write settled: %s, %v, %v", out.Outcome, saved.Phase, session.State)
		}
		if !teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
			t.Fatal("the next daemon lost the accepted stop")
		}
		// The next daemon loads its controller from the store.
		ctl.State.Sessions.IndexMut(op.Selection.SessionID).State = session.State
		executor := &noticeRecorder{}
		for pass := 1; pass <= 2; pass++ {
			_, saved, session, restarted := recoverMissingMoveSource(t, &ctl, manager, saved, executor, executor)
			if restarted {
				t.Fatalf("pass %d restarted the agent", pass)
			}
			requireMissingMoveSourceSettled(t, pass, &saved, session, path, advice)
			lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendAccepted), core.WorkerSuspendAccepted)
		}
	})
	t.Run("after the write", func(t *testing.T) {
		ctl, root, op, path, advice := missingMoveSourceFixture(t, "managed")
		handoff := &moveHandoffExecutor{at: "settle stopped worker", next: true}
		_, saved, session, _ := recoverMissingMoveSource(t, &ctl, manager, op, handoff, &handoff.noticeRecorder)
		requireMissingMoveSourceSettled(t, 1, &saved, session, path, advice)
		if missingMoveSourceAwaited(t, &saved, session) {
			t.Fatal("the daemon would retry a settled Move")
		}
		if !teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
			t.Fatal("the handoff did not interrupt clearing the stop's records")
		}
		executor := core.ProcessExecutor{}
		stale, err := originDeltaSuspendLoad(&ctl, op.Selection.SessionID, executor)
		requireNoError(t, err)
		retry, err := originDeltaSuspendLoad(&ctl, op.Selection.SessionID, executor)
		requireNoError(t, err)
		requireNoError(t, retry.accept(executor, false, true))
		if retry.operation == stale.operation || retry.restart != nil {
			t.Fatal("a later Suspend reused the stale stop")
		}
	})
	requireNoError(t, manager.Shutdown.Shutdown(t.Context()))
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
			var missing *missingMoveSource
			if errors.As(err, &missing) {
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

// offlineMoveSource fails every Podman command with failure.
type offlineMoveSource struct {
	core.ProcessExecutor
	failure error
}

func (e offlineMoveSource) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Program == "podman" {
		return core.CommandOutput{}, e.failure
	}
	return e.ProcessExecutor.Execute(command)
}

func TestMoveReportsFailedSourceInventory(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_INVENTORY_CHILD", core.TestWorkerExecutable()) {
		return
	}
	dir := t.TempDir()
	executor := &offlineMoveSource{failure: errors.New("source offline")}
	controller, session, prepare := bareMoveFixture(t, dir, executor)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	controller.State.Sessions.Insert(session.ID, session)
	logs := captureSessionLog(t)
	failed, err := prepare(nil)
	requireNoError(t, err)
	if failed.SuspendPreflight != nil || failed.SuspendPreflightFailure == nil || !strings.Contains(failed.SuspendPreflightFailure.Detail, "offline") {
		t.Fatalf("missing source inventory failure: %+v", failed.SuspendPreflightFailure)
	}
	got := logs.text()
	_, afterLevel, _ := strings.Cut(got, "level=ERROR ")
	line, _, _ := strings.Cut(afterLevel, "\n")
	if strings.Count(got, "level=ERROR ") != 1 || !strings.Contains(line, "session_id="+session.ID+" ") || !strings.Contains(line, executor.failure.Error()) {
		t.Errorf("want one ERROR naming the session and offline cause, got:\n%s", got)
	}
	for _, cause := range []error{core.ErrOperationCancelled, core.RefusalPrecondition("source unavailable")} {
		logs.reset()
		executor.failure = fmt.Errorf("probe source: %w", cause)
		failed, err := prepare(nil)
		requireNoError(t, err)
		if failed.SuspendPreflightFailure == nil || !strings.Contains(failed.SuspendPreflightFailure.Detail, executor.failure.Error()) {
			t.Fatalf("expected inventory failure for %v, got %+v", cause, failed.SuspendPreflightFailure)
		}
		if got := logs.text(); strings.Contains(got, "level=ERROR ") {
			t.Errorf("unexpected ERROR for %v:\n%s", cause, got)
		}
	}
	// A local checkout moving from a retired target can be inventoried.
	session.TargetTemplateID = "retired"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "worker", session.ID)}
	session.ProjectDirectory = &dir
	session.AdditionalMounts = nil
	controller.State.Sessions.Insert(session.ID, session)
	checked, err := prepare(nil)
	requireNoError(t, err)
	if checked.SuspendPreflight == nil || checked.SuspendPreflightFailure != nil {
		t.Fatalf("local inventory failed: %+v", checked.SuspendPreflightFailure)
	}
	// A missing checkout refuses the Move. The words reach the client, so
	// they name no path and point to the trace, which has it.
	removed := filepath.Join(dir, "removed")
	session.ProjectDirectory = &removed
	controller.State.Sessions.Insert(session.ID, session)
	logs.reset()
	_, err = prepare(nil)
	refusal, ok := core.RefusalOf(err)
	trace := core.MjCommand("trace --session " + session.ID)
	if !ok || refusal.IsFinal() || strings.Contains(refusal.Error(), removed) || !strings.Contains(refusal.Error(), trace) || strings.Contains(alternateErrorText(err), removed) {
		t.Fatalf("missing checkout refusal: %v", alternateErrorText(err))
	}
	if french := refusal.MessageIn(l10n.For("fr")); french == refusal.Error() || strings.Contains(french, removed) {
		t.Fatalf("refusal is not worded in French without the path: %s", french)
	}
	if got := logs.traced(session.ID, removed); got != 1 {
		t.Fatalf("%d session log lines name %s, want 1:\n%s", got, removed, logs.text())
	}
}

// Confirming a Move whose source cannot be inventoried refuses it with the
// reason on one terminal line, since `mj move` prints the refusal as it is,
// and with no dangling separator when nothing printable is left.
func TestMoveConfirmationRefusesFailedInventoryOnOneTerminalLine(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_INVENTORY_REFUSAL_CHILD", core.TestWorkerExecutable()) {
		return
	}
	const refusal = "Move could not inventory the source checkout; restore access and prepare Move again"
	executor := &offlineMoveSource{}
	controller, session, prepare := bareMoveFixture(t, t.TempDir(), executor)
	session.State = core.SessionStateParked
	session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	controller.State.Sessions.Insert(session.ID, session)
	for _, tc := range []struct{ failure, want string }{
		{"source\x1b]0;owned\x07 offline\r\nnext", refusal + ": source offline next"},
		{"\x1b[2J\r\n\t", refusal},
	} {
		executor.failure = errors.New(tc.failure)
		preparation, err := prepare(nil)
		requireNoError(t, err)
		admission := store.SessionAdmission(session.ID)
		catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
		_, err = controller.MoveSessionManagedControlledWithAdmission(context.Background(), &admission, catalog, core.MoveSessionRequest{
			Preparation: preparation, AcknowledgeInterruption: true,
		}, nil, executor, nil, func() { t.Error("a Move without an inventory was accepted") }, LifecycleWorker{}, nil)
		admission.Release()
		if err == nil || err.Error() != tc.want {
			t.Errorf("refusal for %q = %v, want %q", tc.failure, err, tc.want)
		}
	}
}

func TestSuspendPreflightRefusesMissingConfiguredBundle(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "suspend-missing-bundle"
	const bundleID = "lost-project"
	controller, workerRoot := interruptedLocalSuspendFixture(t, t.TempDir(), sessionID)
	controller.State.Sessions.IndexMut(sessionID).BundleID = bundleID
	PersistControllerFixture(&controller)
	// An accepted suspend still needs origin-delta capture after the bundle disappears.
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, "private-operation"))

	_, err := controller.SuspendPreflight(sessionID, true, false, false, core.ProcessExecutor{})
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("expected a localized missing bundle refusal, got %v", err)
	}
	english := refusal.Message()
	if !strings.Contains(english, bundleID) || !strings.Contains(strings.ToLower(english), "restore") {
		t.Fatalf("expected instructions to restore the missing bundle, got %q", english)
	}
	for _, language := range []l10n.Language{"es", "fr", "pt-BR"} {
		message := refusal.MessageIn(l10n.For(language))
		if message == english || !strings.Contains(message, bundleID) || !strings.Contains(message, "config.toml") {
			t.Errorf("%s refusal = %q", language, message)
		}
		if strings.Contains(message, workerRoot) || strings.Contains(message, "private-operation") {
			t.Errorf("unexpected diagnostic in refusal: %q", message)
		}
	}
}

// #2502: the check passed even though Suspend refused the missing directory.
func TestSuspendPreflightMissingManagedDirectory(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	// Resume rebuilds only an Error session, so a live (Running or Parked)
	// preview keeps the repair in place and offers no Resume.
	for _, tc := range []struct {
		name  string
		state core.SessionState
		saved bool
	}{
		{"primary", core.SessionStateRunning, false},
		{"subdirectory", core.SessionStateRunning, false},
		{"primary", core.SessionStateRunning, true},
		{"primary", core.SessionStateParked, true},
		{"primary", core.SessionStateError, true},
	} {
		name := tc.name
		t.Run(fmt.Sprintf("%s-%s-saved=%v", name, tc.state, tc.saved), func(t *testing.T) {
			id := fmt.Sprintf("missing-%s-%s-%v", name, tc.state, tc.saved)
			dir := t.TempDir()
			ctl, root := interruptedLocalSuspendFixture(t, dir, id)
			ctl.State.EnvironmentOwners.Insert(id, id)
			session := ctl.State.Sessions.IndexMut(id)
			session.State = tc.state
			if tc.saved {
				session.Checkpoint = &core.CheckpointMetadata{ArchivePath: "older.tar", Sha256: strings.Repeat("a", 64), CreatedAt: session.CreatedAt}
			}
			var surviving string
			switch name {
			case "primary":
				session.Project = &core.ProjectBundleSnapshot{Bundle: core.ProjectBundle{
					PrimaryRepo: "app",
					Repositories: []core.ProjectRepository{
						{ID: "docs", Destination: "docs"},
						{ID: "app", Destination: "app"},
					},
				}}
				surviving = filepath.Join(root, "docs")
				lifecycleBGit(t, root, nil, "init", "docs")
			case "subdirectory":
				origin, checkout := initManagedCloneWithOrigin(t, dir, id)
				attachLocalManagedClone(session, checkout, origin)
				session.ManagedWorktree.SourceProjectDirectory = filepath.Join(origin, "removed")
				session.ProjectDirectory = ctlStr(filepath.Join(checkout, "removed"))
				surviving = checkout
			}
			sibling := filepath.Join(surviving, "unsaved")
			requireNoError(t, os.WriteFile(sibling, []byte("keep me"), 0600))
			resume := core.MjCommand("resume --session " + id)
			trace := core.MjCommand("trace --session " + id)
			resumable := tc.saved && tc.state == core.SessionStateError
			// Only Suspend offers --history-only, and it loses a live session's saved copy.
			requireAdvice := func(preview core.SuspendPreflight, suspend bool) (english, french string) {
				t.Helper()
				if len(preview.Blockers) != 1 || preview.Blockers[0].Kind != core.SuspendBlockerMissingManagedCheckout {
					t.Fatalf("want one missing working directory blocker, got %+v", preview.Blockers)
				}
				english = preview.Blockers[0].Remedy
				preview.Localize(l10n.For("fr"))
				body, err := json.Marshal(preview)
				requireNoError(t, err)
				var received core.SuspendPreflight
				requireNoError(t, json.Unmarshal(body, &received))
				french = received.Blockers[0].Remedy
				for _, text := range []string{english, french} {
					if got := strings.Contains(text, resume); got != resumable {
						t.Errorf("suspend=%v, %s, saved=%v: Resume offered=%v: %s", suspend, tc.state, tc.saved, got, text)
					}
					if got := strings.Contains(text, trace); got == resumable {
						t.Errorf("suspend=%v, %s, saved=%v: trace pointer=%v: %s", suspend, tc.state, tc.saved, got, text)
					}
					if strings.Contains(text, dir) {
						t.Errorf("advice names a path: %s", text)
					}
					if got := strings.Contains(text, "--history-only"); got != suspend {
						t.Errorf("suspend=%v: --history-only offered=%v: %s", suspend, got, text)
					}
				}
				// A saved copy is named where Resume rebuilds from it or Suspend would lose it.
				wantSavedCopy := tc.saved && (suspend || resumable)
				wantLossWarning := tc.saved && suspend
				for _, check := range []struct{ text, saved, loss string }{
					{english, "saved copy", "in the workspace and in the saved copy are then lost"},
					{french, "copie enregistrée", "l'espace de travail et de la copie enregistrée seront alors perdues"},
				} {
					text := check.text
					if strings.Contains(text, check.saved) != wantSavedCopy || strings.Contains(text, check.loss) != wantLossWarning {
						t.Errorf("suspend=%v, saved=%v: want saved copy %v and loss warning %v: %s", suspend, tc.saved, wantSavedCopy, wantLossWarning, text)
					}
				}
				return english, french
			}
			for _, dryRun := range []bool{false, true} {
				preflight, err := ctl.SuspendPreflight(id, dryRun, false, false, core.ProcessExecutor{})
				requireNoError(t, err)
				_, french := requireAdvice(preflight, true)
				if !tc.saved && !strings.Contains(french, "Restaurez-le") {
					t.Errorf("dryRun=%v: missing French recovery instructions: %s", dryRun, french)
				}
			}
			closePreview, err := ctl.ClosePreflight(id, core.ProcessExecutor{})
			requireNoError(t, err)
			english, french := requireAdvice(closePreview, false)
			want := "Restaurez le répertoire"
			if resumable {
				want = "pour le recréer à partir de la copie enregistrée."
			} else {
				requireRepairAdvice(t, english)
			}
			if !strings.Contains(french, want) {
				t.Errorf("wrong French Close advice: %s", french)
			}
			history, err := ctl.SuspendPreflight(id, false, false, true, core.ProcessExecutor{})
			requireNoError(t, err)
			if history.HasBlockers() {
				t.Fatalf("history-only blocked: %+v", history.Blockers)
			}
			if got, err := os.ReadFile(sibling); err != nil || string(got) != "keep me" {
				t.Fatalf("a preview changed the surviving sibling: %q, %v", got, err)
			}
		})
	}
}

func TestLegacyAttachedHistoryOnlyPreflight(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		kind              string
		withoutGit, allow bool
	}{
		{kind: "plain", allow: true},
		{kind: "plain-unavailable", withoutGit: true, allow: true},
		{kind: "unborn", allow: true},
		{kind: "git"},
		{kind: "git-unavailable", withoutGit: true},
		{kind: "nested", withoutGit: true},
		{kind: "broken-link"},
		{kind: "loop", withoutGit: true},
		{kind: "dangling", withoutGit: true},
		{kind: "missing"},
	} {
		kind := tc.kind
		t.Run(kind, func(t *testing.T) {
			id := "legacy-" + kind
			ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
			record := ctl.State.Sessions.IndexMut(id)
			path := t.TempDir()
			switch kind {
			case "git", "git-unavailable":
				path = CommittedRepository(t)
			case "nested":
				path = filepath.Join(CommittedRepository(t), "nested")
			case "dangling":
				requireNoError(t, os.Symlink("unmounted", filepath.Join(path, ".git")))
			case "loop":
				requireNoError(t, os.Symlink(".git", filepath.Join(path, ".git")))
			case "unborn":
				store.TestGit(path, []string{"init", "-q"})
			case "broken-link":
				gitfile := "gitdir: " + filepath.Join(path, "unmounted") + "\n"
				requireNoError(t, os.WriteFile(filepath.Join(path, ".git"), []byte(gitfile), 0o644))
			case "missing":
				path = filepath.Join(path, "missing")
			}
			record.ProjectDirectory = &path
			record.Project = nil
			record.State = core.SessionStateRunning
			PersistControllerFixture(&ctl)
			ctl.State.EnvironmentOwners.Insert(id, id)
			if tc.withoutGit {
				t.Setenv("PATH", t.TempDir())
			}
			executor := core.ProcessExecutor{}
			results := map[string]error{}
			for stage, dryRun := range map[string]bool{"public": false, "dry run": true} {
				pre, err := ctl.SuspendPreflight(id, dryRun, false, true, executor)
				results[stage] = err
				if tc.allow && pre.HasBlockers() {
					t.Errorf("%s: blocked: %+v", stage, pre.Blockers)
				}
			}
			_, results["actual"] = ctl.checkOriginDeltaPreflight(id, &core.SuspendConsent{HistoryOnly: true}, nil, nil, CheckpointRetryWithoutCheckpoint, executor)
			results["before publish"] = CheckpointRetryWithoutCheckpoint.validateHistoryOnlyBeforePublish(t.Context(), ctl.State.Sessions.Index(id), &ctl.Config, executor)
			if kind == "dangling" {
				results["validate"] = CheckpointRetryWithoutCheckpoint.ValidateHistoryOnlySuspend(ctl.State.Sessions.Index(id), &ctl.Config, executor)
			}
			if kind == "plain" {
				results["nil executor"] = CheckpointRetryWithoutCheckpoint.ValidateHistoryOnlySuspend(ctl.State.Sessions.Index(id), &ctl.Config, nil)
			}
			for stage, err := range results {
				switch {
				case !tc.allow || stage == "nil executor":
					if reason, ok := core.RefusalOf(err); !ok || !strings.Contains(reason.Message(), "no recorded network origin") {
						t.Errorf("%s: expected missing origin refusal, got %v", stage, err)
					}
				case err != nil:
					t.Errorf("%s: unexpected refusal: %v", stage, err)
				}
			}
		})
	}
}

func TestInterruptedClosePinnedHistoryOnlyLiveCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	path := CommittedRepository(t)
	ctl, id := pinnedHistoryFixture(t, "live-history", path, acceptedRawSession(t, path).Project)
	// The same generation would be refused for a fresh capture.
	if err := CheckpointRetryWithoutCheckpoint.ValidateHistoryOnlySuspend(ctl.State.Sessions.Index(id), &ctl.Config, core.ProcessExecutor{}); !errors.Is(err, errHistoryOnlyOrigin) {
		t.Fatalf("fresh capture without a recorded origin: %v", err)
	}
	before, err := store.LoadPublishedGeneration(id)
	requireNoError(t, err)
	pre, err := ctl.SuspendPreflight(id, true, false, true, core.ProcessExecutor{})
	requireNoError(t, err)
	if len(pre.Blockers) != 0 {
		t.Fatalf("pinned history-only dry run blocked: %+v", pre.Blockers)
	}
	after, err := store.LoadPublishedGeneration(id)
	requireNoError(t, err)
	if before == nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run changed published generation: before %+v, after %+v", before, after)
	}
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer shutdownLatchSessionManager(ctx, t, manager)
	admission := store.SessionAdmission(id)
	deferred, err := ctl.RecoverInterruptedCloseManaged(ctx, &admission, id, core.ProcessExecutor{}, &manager.Control, &core.SuspendConsent{HistoryOnly: true}, nil, SuspendSettlementSuspend)
	record, readErr := store.ReadDurableSessionRecord(id)
	requireNoError(t, readErr)
	if err != nil || deferred || record.State != core.SessionStateStopped || record.Target != nil {
		if record.LastCheckpointError != nil {
			t.Logf("checkpoint error: %s", *record.LastCheckpointError)
		}
		t.Fatalf("pinned history-only recovery: deferred %v state %v target %v error %v", deferred, record.State, record.Target, err)
	}
	_, err = os.Stat(filepath.Join(path, "nested", "file.txt"))
	requireNoError(t, err)
}

func TestSuspendMissingCheckoutWithoutOriginOrCheckpoint(t *testing.T) {
	t.Parallel()
	const child = "MJ_TEST_MISSING_RAW_NO_ORIGIN"
	if !teInChild(t, child, []string{"running", "parked"}, func(test *targets.IsolatedTest, _, _ string) {
		test.Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion)).
			Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification)
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	const id = core.LatchRelaySession
	ctl, channels, handle := unscopedCheckpointWorker(t, ctx)
	WaitUntilTheActorServesAgain(ctx, handle)
	session := ctl.State.Sessions.IndexMut(id)
	path := *session.ProjectDirectory
	session.Checkpoint = nil
	ctl.Config.Bundles[session.BundleID] = store.LocalBundle(path)
	want := core.SessionStateError
	if os.Getenv(child) == "parked" {
		session.State = core.SessionStateParked
		want = core.SessionStateParked
	}
	requireNoError(t, store.SaveSession(session))
	requireNoError(t, os.RemoveAll(path))
	logs := captureSessionLog(t)
	executor := newFenceFixtureExecutor(t, core.ProcessExecutor{})
	executor.publishFiles = true
	admission := store.SessionAdmission(id)
	t.Cleanup(admission.Release)
	_, err := ctl.SuspendSessionManagedControlled(ctx, &admission, id, executor, &channels.Control, &core.SuspendConsent{}, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
	if !errors.Is(err, errHistoryOnlyOrigin) {
		t.Fatalf("want missing network origin, got %v", err)
	}
	record := lifecycleCRequireDurableState(t, id, want, err.Error())
	generation, loadErr := store.LoadPublishedGeneration(id)
	requireNoError(t, loadErr)
	if generation != nil || record.Checkpoint != nil {
		t.Fatal("refused Suspend published a checkpoint")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.IsFinal() || !strings.Contains(refusal.Error(), "Recreate the directory") ||
		!strings.Contains(refusal.Error(), "--history-only cannot rebuild") ||
		!strings.Contains(refusal.Error(), "trace --session "+id) || strings.Contains(alternateErrorText(err), path) {
		t.Errorf("want a retryable missing-directory refusal with trace advice, got %v", alternateErrorText(err))
	}
	if got := logs.traced(id, path); got != 1 {
		t.Errorf("got %d session warnings naming the directory, want 1:\n%s", got, logs.text())
	}
}

// #3464: only a session capturing its own checkout needs a recorded origin.
func TestHistoryOnlyPreflightAttachedOwnership(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	path := CommittedRepository(t)
	for _, kind := range []string{"running", "borrower", "stopped", "stopped-targetless", "failed-targetless", "unbound"} {
		t.Run(kind, func(t *testing.T) {
			id := "history-" + kind
			ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
			record := ctl.State.Sessions.IndexMut(id)
			record.ProjectDirectory = &path
			record.Project = nil
			record.State = core.SessionStateRunning
			switch kind {
			case "stopped", "stopped-targetless":
				record.State = core.SessionStateStopped
			case "failed-targetless":
				record.State = core.SessionStateError
			}
			if strings.HasSuffix(kind, "-targetless") {
				record.Target = nil
			}
			PersistControllerFixture(&ctl)
			switch kind {
			case "borrower":
				// Migration 157 retained paths copied from the owner by older daemons.
				owner := *record
				owner.ID = "history-parent"
				ctl.State.Sessions.Insert(owner.ID, owner)
				ctl.State.EnvironmentOwners.Insert(owner.ID, owner.ID)
				ctl.State.EnvironmentOwners.Insert(id, owner.ID)
			case "unbound":
				ctl.State.EnvironmentOwners.Remove(id)
			}
			_, attached := ctl.State.Sessions.Index(id).RecordCheckout().(core.CheckoutAttached)
			owns, known := ctl.State.OwnsEnvironment(id)
			if !attached || known != (kind != "unbound") || owns != (known && kind != "borrower") {
				t.Fatalf("attached=%t owns=%t known=%t", attached, owns, known)
			}
			_, err := ctl.SuspendPreflight(id, true, false, true, core.ProcessExecutor{})
			switch kind {
			case "running":
				if !errors.Is(err, errHistoryOnlyOrigin) {
					t.Fatalf("expected origin refusal, got %v", err)
				}
			case "unbound":
				if err == nil || err.Error() != "session has no environment binding" {
					t.Fatalf("expected missing binding, got %v", err)
				}
			default:
				requireNoError(t, err)
			}
		})
	}
}

func legacySuspendProbe(t *testing.T, readmit error) *checkpointTestsExecutor {
	t.Helper()
	yielded, probed, finished := false, false, false
	t.Cleanup(func() {
		if yielded || !probed || !finished {
			t.Errorf("legacy checkout probe: yielded=%t probed=%t finished=%t", yielded, probed, finished)
		}
	})
	return &checkpointTestsExecutor{
		beginResumable: func() error {
			if yielded {
				t.Fatal("nested yield")
			}
			yielded = true
			return nil
		},
		endResumable: func(string) error {
			yielded = false
			if probed && !finished {
				finished = true
				return readmit
			}
			return nil
		},
		execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose == "resolve project checkout" {
				probed = true
				if !yielded {
					t.Error("legacy checkout probe held upgrade admission")
				}
			}
			return core.ProcessExecutor{}.Execute(cmd)
		},
	}
}

func TestHistoryOnlySuspendPreflightYieldsForLegacyDirectoryProbe(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "legacy-preflight"
	ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	session.State = core.SessionStateRunning
	session.ProjectDirectory = ctlStr(CommittedRepository(t))
	session.Project = nil
	PersistControllerFixture(&ctl)
	admission := store.SessionAdmission(id)
	defer admission.Release()
	_, err := ctl.SuspendSessionManagedControlled(t.Context(), &admission, id, legacySuspendProbe(t, nil), nil, &core.SuspendConsent{HistoryOnly: true}, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
	if !errors.Is(err, errHistoryOnlyOrigin) {
		t.Fatalf("expected missing origin refusal, got %v", err)
	}
}

func TestSuspendFailedRestartLegacyAdviceHandoff(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "restart-advice-handoff"
	ctl, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	session := ctl.State.Sessions.IndexMut(id)
	// Legacy attached directory without a recorded origin or project shape.
	session.ProjectDirectory = ctlStr(t.TempDir())
	session.Project = nil
	clear(ctl.Config.Profiles)
	PersistControllerFixture(&ctl)
	attempt, err := originDeltaSuspendLoad(&ctl, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, false, true))
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
	admission := store.SessionAdmission(id)
	failure := errors.New("capture failed")
	executor := legacySuspendProbe(t, errors.New("handoff during restart advice"))
	manager := sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}
	_, err = store.RunAdmitted(t.Context(), &admission, id, func(ctx context.Context) (struct{}, error) {
		capture := &suspendCapture{manager: &manager, retry: CheckpointRetryWithoutCheckpoint}
		defer capture.release()
		return struct{}{}, ctl.restartAfterRefusedOriginDelta(ctx, &admission, id, executor, capture, &attempt, session, failure)
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost original failure after handoff: %v", err)
	}
	requireErrorContains(t, err, "session profile is missing")
	lifecycleCRequireDurableState(t, id, core.SessionStateClosing, err.Error())
	requireClosingRollback(t, id, root, failure.Error())
}

// replacementResume is a stopped session attached to a directory that was
// deleted after Suspend (#2429), and a directory holding the user's files to
// resume it in.
type replacementResume struct {
	restoreEdits              bool
	gitFault                  func(*core.CommandSpec) error // fails a Git command as a lost connection would
	id, original, replacement string
	replacementProject        string // PrepareDirectoryProject's reading of the replacement, as JSON
	binding, userFiles        string // what the record and the replacement hold before Resume
	ctl                       *Controller
	failed                    []string // the commands the executor failed, as "program: purpose"
}

func newReplacementResume(t *testing.T, id string, withProject, keepOriginal, managed bool) *replacementResume {
	t.Helper()
	root := t.TempDir()
	r := &replacementResume{id: id, original: filepath.Join(root, "original"), replacement: filepath.Join(root, "replacement")}
	for _, dir := range []string{r.original, filepath.Join(r.replacement, "src")} {
		requireNoError(t, os.MkdirAll(dir, 0o777))
	}
	requireNoError(t, os.WriteFile(filepath.Join(r.replacement, "src", "notes.md"), []byte("the user's notes\n"), 0o640))
	local := core.TargetTemplateLocalBare{}
	original, err := PrepareDirectoryProject(local, r.original, core.ProcessExecutor{})
	requireNoError(t, err)
	replacement, err := PrepareDirectoryProject(local, r.replacement, core.ProcessExecutor{})
	requireNoError(t, err)
	encoded, err := core.SerdeJSON(replacement.Project)
	requireNoError(t, err)
	r.replacementProject = string(encoded)
	if !keepOriginal {
		requireNoError(t, os.RemoveAll(r.original))
	}

	archives := filepath.Join(os.Getenv("MJ_DATA_DIR"), "archives")
	requireNoError(t, os.MkdirAll(archives, 0o777))
	checkpointMetadata := WriteCheckpointGateArchive(archives, id, 7)
	home := filepath.Join(root, "profile")
	requireNoError(t, os.MkdirAll(home, 0o777))
	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, home)
	config.Bundles["attached-project"] = store.LocalBundle(r.original)
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local-bare"
	session.BundleID = "attached-project"
	session.ProjectDirectory = &r.original
	session.Checkpoint = &checkpointMetadata
	if withProject {
		session.Project = original.Project
	}
	if managed {
		worktree := *ManagedRawSession(core.ManagedWorktreeTargetLocal{}).ManagedWorktree
		worktree.WorktreeRoot = filepath.Join(worktree.SourceRepository, ".mj", "worktrees", id)
		worktree.Branch = "mj/" + id
		session.ManagedWorktree = &worktree
		session.ProjectDirectory = &worktree.WorktreeRoot
	}
	r.ctl = preflightController(config, session)
	requireNoError(t, store.SaveState(&r.ctl.State))
	r.binding, r.userFiles = r.recordedBinding(t), r.replacementFiles(t)
	return r
}

// recordedBinding is the durable record's directory, project, bundle and state.
func (r *replacementResume) recordedBinding(t *testing.T) string {
	t.Helper()
	record, err := store.LoadSessionRecord(r.id)
	requireNoError(t, err)
	project, err := core.SerdeJSON(record.Project)
	requireNoError(t, err)
	directory := ""
	if record.ProjectDirectory != nil {
		directory = *record.ProjectDirectory
	}
	return fmt.Sprintf("%s %q %q %v %s", record.State, directory, record.BundleID, record.Target, project)
}

// replacementFiles lists the replacement directory's entries, modes and contents.
func (r *replacementResume) replacementFiles(t *testing.T) string {
	t.Helper()
	var listing strings.Builder
	requireNoError(t, filepath.WalkDir(r.replacement, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data := []byte(nil)
		if !entry.IsDir() {
			data, err = os.ReadFile(path)
		}
		fmt.Fprintf(&listing, "%s %s %q\n", path, info.Mode(), data)
		return err
	}))
	return listing.String()
}

// resume asks to resume in directory on target. Every command except Git
// fails, so Resume ends before it starts a worker; the session is then rolled
// back. onAccepted runs when Resume acknowledges the request.
func (r *replacementResume) resume(t *testing.T, target, directory string, receipt *core.ResumeRepositorySourceReceipt, onAccepted func()) error {
	t.Helper()
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "git" {
			if r.gitFault != nil {
				if err := r.gitFault(command); err != nil {
					return core.CommandOutput{}, err
				}
			}
			return core.ProcessExecutor{}.Execute(command)
		}
		r.failed = append(r.failed, command.Program+": "+command.Purpose)
		return core.CommandOutput{Status: 1, Stderr: []byte("stop before the worker starts")}, nil
	}}
	return store.WorkerTestScopeAsync(context.Background(), r.id, func(ctx context.Context) error {
		_, err := r.ctl.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
			ctx, r.id, "codex", target, store.SessionResumeOptions{ProjectDirectory: &directory, RestoreUncommittedEdits: r.restoreEdits}, receipt, executor, onAccepted)
		return err
	})
}

// A Resume into a replacement directory rebinds the session when it accepts
// the request. When it then fails before a worker starts, the session returns
// to the deleted directory and project it had, and the user's files are as
// they were (#2429).
func TestFailedResumeInAReplacementDirectoryRestoresTheDeletedOne(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, withProject := range []bool{true, false} {
		r := newReplacementResume(t, fmt.Sprintf("%032x", i+1), withProject, false, false)
		wantProject := "null"
		if withProject {
			wantProject = r.replacementProject
		}
		var accepted bool
		err := r.resume(t, "local-bare", r.replacement, nil, func() {
			accepted = true
			record, err := store.LoadSessionRecord(r.id)
			requireNoError(t, err)
			project, err := core.SerdeJSON(record.Project)
			requireNoError(t, err)
			if record.ProjectDirectory == nil || *record.ProjectDirectory != r.replacement || string(project) != wantProject || record.BundleID != "attached-project" {
				t.Errorf("project %v: when accepted the record held %v, %s, bundle %q", withProject, record.ProjectDirectory, project, record.BundleID)
			}
		})
		if err == nil || !accepted {
			t.Fatalf("project %v: Resume accepted = %v, err = %v; want accepted, then a failure", withProject, accepted, err)
		}
		// The only failure is the harness's launch preflight, which runs
		// before any worker starts.
		if want := []string{"sh: preflight managed harness Node.js"}; !slices.Equal(r.failed, want) || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
			t.Fatalf("project %v: failed commands %q, error %s; want only %q", withProject, r.failed, alternateErrorText(err), want)
		}
		if got := r.recordedBinding(t); got != r.binding {
			t.Errorf("project %v: after the failure the record is %s, want %s", withProject, got, r.binding)
		}
		if got := r.replacementFiles(t); got != r.userFiles {
			t.Errorf("project %v: the replacement directory changed to %s, was %s", withProject, got, r.userFiles)
		}
		if _, err := os.Lstat(r.original); !os.IsNotExist(err) {
			t.Errorf("project %v: the deleted directory exists again: %v", withProject, err)
		}
	}
}

// Resume refuses a replacement it cannot use before it accepts the request,
// so the session and the user's files stay as they were (#2429).
func TestResumeRefusesAReplacementDirectoryItCannotUse(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, tc := range []struct {
		name                  string
		keepOriginal, managed bool
		target, directory     string // a directory is relative to the replacement; "" is the replacement itself
	}{
		{name: "the original exists", keepOriginal: true},
		{name: "a managed checkout", managed: true},
		{name: "another target", target: "ssh-bare"},
		{name: "a missing directory", directory: "absent"},
		{name: "a file", directory: "src/notes.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+3), true, tc.keepOriginal, tc.managed)
			target := cmp.Or(tc.target, "local-bare")
			var accepted bool
			err := r.resume(t, target, filepath.Join(r.replacement, tc.directory), nil, func() { accepted = true })
			if _, refused := core.RefusalOf(err); !refused || accepted {
				t.Errorf("accepted = %v, err = %v; want a refusal before acceptance", accepted, err)
			}
			if got := r.recordedBinding(t); got != r.binding {
				t.Errorf("the record is %s, want %s", got, r.binding)
			}
			if got := r.replacementFiles(t); got != r.userFiles {
				t.Errorf("the replacement directory changed to %s, was %s", got, r.userFiles)
			}
		})
	}
}
