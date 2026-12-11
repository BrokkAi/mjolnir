package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type unresponsiveRecoveryExecutor struct {
	core.CancellableProcessExecutor
	gate                                           *core.RecoveryGate
	id                                             string
	missingAfterPublish, checkPermit               bool
	published, staged, linked, promoted, restarted bool
}

func (e *unresponsiveRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("alive\n")}, nil
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "test installed digest":
		return core.CommandOutput{Stdout: []byte("old")}, nil
	case "verify shared Mjolnir worker":
		if !e.published || e.missingAfterPublish {
			return core.CommandOutput{Status: 1}, nil
		}
		return core.CommandOutput{}, nil
	case "publish and link Mjolnir worker":
		e.published = true
		return core.CommandOutput{}, nil
	case "link shared Mjolnir worker":
		e.linked = true
		return core.CommandOutput{}, nil
	case "remove completed worker upload", "collect unused worker builds", "discard private worker staging":
		return core.CommandOutput{}, nil
	case "install the prepared Mjolnir worker":
		e.promoted = true
		return core.CommandOutput{}, nil
	case "test restart":
		e.restarted = true
		return core.CommandOutput{}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
}

func (e *unresponsiveRecoveryExecutor) ExecuteWithStdinWithoutDeadline(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !e.checkPermit {
		_, err := io.Copy(io.Discard, input)
		e.staged = err == nil
		return core.CommandOutput{}, err
	}
	attempt, refusal := e.gate.TryStart(e.id, core.BackgroundWorkRelayRecovery)
	if refusal != nil {
		return core.CommandOutput{}, errors.New("publication held recovery admission")
	}
	defer attempt.Release()
	admission := attempt.Admission()
	defer admission.Release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	permit, err := store.WorkerPermitAcquire(ctx, e.id, admission)
	if err != nil {
		return core.CommandOutput{}, fmt.Errorf("publication held worker permit: %w", err)
	}
	permit.Release()
	_, err = io.Copy(io.Discard, input)
	e.staged = err == nil
	return core.CommandOutput{}, err
}

func TestWindowsUnresponsiveRecoveryPreparesOutsidePermit(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_RECOVERY_PERMIT_CHILD"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	target := core.TargetLocatorSshBare{Host: "windows-recovery-test", Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows-recovery-test", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	gate := core.NewRecoveryGate()
	var fixture *unresponsiveRecoveryExecutor
	outcome, err := recoverWorkerForSession(context.Background(), gate, plan, true, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		if fixture == nil {
			fixture = &unresponsiveRecoveryExecutor{gate: gate, id: id, checkPermit: true}
		}
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedUnresponsive || !fixture.staged || !fixture.published || !fixture.linked || !fixture.promoted || !fixture.restarted {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

func TestWindowsUnresponsiveRecoveryReportsSecondStoreMiss(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}}
	fixture := &unresponsiveRecoveryExecutor{missingAfterPublish: true}
	_, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, true, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) || !fixture.published || fixture.restarted {
		t.Fatalf("fixture=%+v err=%v", fixture, err)
	}
}
