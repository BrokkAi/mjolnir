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
	for _, source := range []string{"running", "parked"} {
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
			if source == "parked" {
				_, err = controllerRecordSuspendCancellation(&attempt, executor)
				requireNoError(t, err)
			} else {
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
				refusal, ok := core.RefusalOf(err)
				if !ok || !strings.Contains(refusal.Error(), path) || record.LastError == nil || !strings.Contains(*record.LastError, path) {
					t.Fatalf("failure=%v, last error=%v", err, record.LastError)
				}
			}
			for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRestart, core.WorkerLaunchStateFile} {
				lifecycleCRequireAbsent(t, filepath.Join(root, name), name)
			}
			if err := recoverClose(); err == nil || !strings.Contains(err.Error(), "no interrupted close") {
				t.Fatalf("second recovery: %v", err)
			}
			lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerLaunchStateFile), "worker restart")
		})
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}
