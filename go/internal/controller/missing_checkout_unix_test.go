//go:build !windows

package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
				_, err = controllerRecordSuspendCancellation(&attempt, executor)
				requireNoError(t, err)
				if source == "pinned" {
					_, err = store.PublishTestGeneration(id, 1, 0, "first", "{}", false)
					requireNoError(t, err)
					requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
				}
				if source == "recorded" {
					// A failed rollback must not erase the cancellation before handoff.
					requireNoError(t, attempt.recordRestart(errors.New("rollback interrupted"), false, executor))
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
					if record.LastCheckpointError == nil || !strings.Contains(*record.LastCheckpointError, "suspend was cancelled") {
						t.Fatalf("lost cancellation: %v", err)
					}
				}
				if source == "receipt" {
					for _, detail := range []*string{record.LastError, record.LastCheckpointError} {
						if detail == nil || !strings.Contains(*detail, failure) || !strings.Contains(*detail, path) {
							t.Fatalf("missing worker failure or path in %v: %v", detail, err)
						}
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
				retry, err := originDeltaSuspendLoad(&ctl, id, executor)
				requireNoError(t, err)
				requireNoError(t, retry.accept(executor, false, true))
				_, present, err := retry.receipt(executor)
				requireNoError(t, err)
				if retry.operation == attempt.operation || present {
					t.Fatal("retry reused the failed stop")
				}
			}
		})
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}

func TestSuspendMissingCheckoutLegacyBase(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "legacy-base"
	dir := t.TempDir()
	ctl, _ := interruptedLocalSuspendFixture(t, dir, id)
	session := ctl.State.Sessions.IndexMut(id)
	attachLocalManagedClone(session, filepath.Join(dir, ".mj", "clones", id), dir)
	session.ManagedWorktree.BaseCommit = nil
	PersistControllerFixture(&ctl)
	repos, prior, err := ctl.missingCheckoutGit(id, core.ProcessExecutor{})
	if err != nil || prior != nil || len(repos) != 0 {
		t.Errorf("deleted legacy checkout should save history alone: %v %v %v", repos, prior, err)
	}
	for _, test := range []struct {
		name, purpose string
		err           error
	}{
		{"reflog transport", "read the session branch reflog", nil},
		{"head transport", "resolve checkout head commit", nil},
		{"executor", "resolve checkout head commit", errors.New("executor failed")},
		{"cancel", "resolve checkout head commit", core.ErrOperationCancelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Purpose == test.purpose {
					return core.CommandOutput{Status: 255}, test.err
				}
				if cmd.Purpose != "read the session branch reflog" {
					t.Fatalf("unexpected fallback: %s", cmd.Purpose)
				}
				return core.CommandOutput{Status: 128}, nil
			}}
			if _, _, err := ctl.missingCheckoutGit(id, executor); err == nil || (test.err != nil && !errors.Is(err, test.err)) {
				t.Fatalf("expected lookup failure, got %v", err)
			}
		})
	}
}
