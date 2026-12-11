// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `interrupted_parked_suspend_with_raw_export_restores_parked_on_cancel`
// through `failed_move_keep_lookup_recovers_the_accepted_suspend` (part C,
// second file). The Go-only conventions are listed in
// controller_lifecycle_tests_c_test.go.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust `error.to_string()`: the outermost message, without the causes
// `{:#}` adds.
func lifecycleCOutermost(err error) string {
	return core.ErrorChain(err)[0]
}

// Rust: `error.downcast_ref::<LifecycleFailureReason>().copied()`.
func lifecycleCReasonPointer(err error) *sessiontypes.LifecycleFailureReason {
	if reason, ok := lifecycleCReason(err); ok {
		return &reason
	}
	return nil
}

// Rust: `wire::read::<AcceptedSuspend>(root, ACCEPTED).unwrap().unwrap().operation()`.
func lifecycleCAcceptedOperation(t *testing.T, root string) string {
	t.Helper()
	accepted, present, err := core.WorkerSuspendRead[core.AcceptedSuspend](root, core.WorkerSuspendAccepted)
	requireNoError(t, err)
	if !present {
		t.Fatalf("no %s in %s", core.WorkerSuspendAccepted, root)
	}
	return accepted.Operation()
}

// Rust: `wire::read::<SuspendReceipt>(root, name).unwrap().unwrap()`.
func lifecycleCReadReceipt(t *testing.T, root string, name string) core.SuspendReceipt {
	t.Helper()
	receipt, present, err := core.WorkerSuspendRead[core.SuspendReceipt](root, name)
	requireNoError(t, err)
	if !present {
		t.Fatalf("no %s in %s", name, root)
	}
	return receipt
}

func lifecycleCRequireReceiptError(t *testing.T, receipt core.SuspendReceipt, operation string, want string) {
	t.Helper()
	if receipt.Operation != operation {
		t.Fatalf("receipt operation = %q, want %q", receipt.Operation, operation)
	}
	if receipt.Error == nil || *receipt.Error != want {
		t.Fatalf("receipt error = %v, want %q", receipt.Error, want)
	}
}

func lifecycleCRequireAbsent(t *testing.T, path string, what string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s exists: %s", what, path)
	}
}

func lifecycleCRequireDurableState(t *testing.T, sessionID string, want core.SessionState, detail string) *core.SessionRecord {
	t.Helper()
	record, err := store.ReadDurableSessionRecord(sessionID)
	requireNoError(t, err)
	if record == nil {
		t.Fatalf("no durable record of %s", sessionID)
	}
	if record.State != want {
		t.Fatalf("durable state = %v, want %v %s", record.State, want, detail)
	}
	return record
}

func TestInterruptedParkedSuspendWithRawExportRestoresParkedOnCancel(t *testing.T) {
	skipLocalBareOnWindows(t)
	const sessionID = "interrupted-parked-raw-suspend"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	controller, workerRoot := interruptedLocalSuspendFixture(t, directory, sessionID)
	checkout := filepath.Join(directory, "attached")
	requireNoError(t, os.Mkdir(checkout, 0o777))
	controller.State.Sessions.IndexMut(sessionID).ProjectDirectory = &checkout
	controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(directory, "profile"))
	PersistControllerFixture(&controller)
	attempt, err := originDeltaSuspendLoad(&controller, sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true))
	policy, err := controller.explicitSuspendExportPolicy(sessionID)
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDeltaRaw {
		t.Fatalf("export policy = %v", policy)
	}

	// A parked session has no relay for the old close-recovery path to lease.
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	startup := &cancelOnWorkerProbe{}
	admission := store.SessionAdmission(sessionID)
	teardown := BeforeClose(func(context.Context) error { panic("cancelled suspend entered teardown") })
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		startup,
		&manager.Control,
		&core.SuspendConsent{},
		teardown,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the cancelled parked suspend recovered")
	if !startup.CancellationRequested() {
		t.Fatal(lifecycleCLossyChain(err))
	}
	lifecycleCRequireSuspendPending(t, err)
	accepted := lifecycleCAcceptedOperation(t, workerRoot)
	lifecycleCRequireReceiptError(t, lifecycleCReadReceipt(t, workerRoot, core.WorkerSuspendRestart), accepted, "operation cancelled before parked capture")
	_, recordErr := controller.RecordFailedClose(
		sessionID,
		"Suspend was interrupted during capture startup.",
		lifecycleCReasonPointer(err),
	)
	requireNoError(t, recordErr)
	lifecycleCRequireDurableState(t, sessionID, core.SessionStateClosing, "")

	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		core.ProcessExecutor{},
		&manager.Control,
		&core.SuspendConsent{},
		teardown,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the restored parked suspend recovered")
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	if !strings.Contains(lifecycleCOutermost(err), "cancelled before parked capture") {
		t.Fatal(lifecycleCLossyChain(err))
	}
	lifecycleCRequireDurableState(t, sessionID, core.SessionStateParked, "")
	if info, err := os.Stat(checkout); err != nil || !info.IsDir() {
		t.Fatalf("the checkout is not a directory: %v", err)
	}
	lifecycleCRequireAbsent(t, filepath.Join(workerRoot, core.WorkerSuspendAccepted), "the accepted record")
	lifecycleCRequireAbsent(t, filepath.Join(workerRoot, core.WorkerSuspendRestart), "the restart record")
}

// Hard-won: #1989: cancelled parked capture hid a failed rollback.
func TestCancelledParkedSuspendPreservesRollbackFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	const sessionID = "parked-cancel-rollback-failure"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	controller, _ := interruptedLocalSuspendFixture(t, directory, sessionID)
	checkout := filepath.Join(directory, "attached")
	requireNoError(t, os.Mkdir(checkout, 0o777))
	controller.State.Sessions.IndexMut(sessionID).ProjectDirectory = &checkout
	controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(directory, "profile"))
	PersistControllerFixture(&controller)
	attempt, err := originDeltaSuspendLoad(&controller, sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true))
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer func() { _ = manager.Shutdown.Shutdown(ctx) }()
	startup := &cancelOnWorkerProbe{cleanupFailure: fs.ErrPermission}
	startup.cancelled.Store(true)
	admission := store.SessionAdmission(sessionID)
	previous := *controller.State.Sessions.Index(sessionID)
	_, err = store.RunAdmitted(ctx, &admission, sessionID, func(scoped context.Context) (struct{}, error) {
		return struct{}{}, controller.restartAfterRefusedOriginDelta(scoped, &admission, sessionID, startup, &manager.Control, &attempt, &previous, core.OperationCancelled("operation cancelled before parked capture"))
	})
	var composed *core.CleanupError
	if !errors.As(err, &composed) || !errors.Is(composed.Primary, core.ErrOperationCancelled) || !errors.Is(composed.Cleanup, fs.ErrPermission) {
		t.Fatalf("cancelled parked cleanup lost causes: %s; composed=%#v", alternateErrorText(err), composed)
	}
	if !strings.Contains(alternateErrorText(err), "restore parked session") {
		t.Fatalf("error = %v", err)
	}
}

func TestInterruptedStoppedRawAndPlainSuspendsRollBack(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_STOPPED_RAW_PLAIN_SUSPEND"
	kind, isChild := os.LookupEnv(child)
	if !isChild {
		for _, kind := range []string{"raw", "plain"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
				Env(child, kind).
				Env("MJ_INSTANCE", "stopped-raw-plain").
				Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	var checkout string
	if kind == "raw" {
		_, checkout = initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	} else {
		checkout = filepath.Join(data, "plain")
		requireNoError(t, os.MkdirAll(checkout, 0o777))
	}
	controller, channels, _ := CloseCutControllerWith(ctx, core.SessionStateClosing, false)
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	workerRoot := filepath.Join(data, "stopped-worker", core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
	session.Checkpoint = nil
	session.TargetTemplateID = "local"
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = nil
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	if kind == "plain" {
		bundle := store.LocalBundle(checkout)
		id := bundle.PrimaryRepo
		session.Project = &core.ProjectBundleSnapshot{
			Bundle:           bundle,
			Identities:       map[string]core.RepositoryIdentity{id: core.RepositoryIdentityLocal{Root: checkout}},
			NetworkSources:   map[string]core.NetworkGitSource{},
			PlainDirectories: []string{id},
		}
	}
	PersistControllerFixture(&controller)
	marker := filepath.Join(workerRoot, "started")
	proxy := LatchRelayProxyCommand(filepath.Join(data, "relay"))
	core.InstallFakeWorker(
		workerRoot,
		"hel",
		fmt.Sprintf("case \"$1 $2\" in\n'worker identity-alive') if [ -e '%[1]s.fault' ]; then exit 1; fi; echo dead;;\n'worker liveness') if [ -e '%[1]s' ]; then echo alive; else echo dead; fi;;\n'worker run') touch '%[1]s';;\n'worker proxy') %[2]s;;\n*) exit 1;;\nesac\n", marker, proxy),
	)
	attempt, err := originDeltaSuspendLoad(&controller, core.LatchRelaySession, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, false))
	operation := lifecycleCAcceptedOperation(t, workerRoot)
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{
		Operation:     operation,
		Worker:        core.WorkerIdentity{Pid: ^uint32(0), Start: 0},
		Checkout:      checkout,
		ChildSessions: []string{},
	}))
	fault := filepath.Join(workerRoot, "started.fault")
	requireNoError(t, os.WriteFile(fault, []byte("fail observation"), 0o666))
	admission := store.SessionAdmission(core.LatchRelaySession)
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		core.LatchRelaySession,
		core.ProcessExecutor{},
		&channels.Control,
		&core.SuspendConsent{},
		func(context.Context) error { panic("pending stop entered child cascade") },
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the pending stop recovered")
	lifecycleCRequireSuspendPending(t, err)
	lifecycleCRequireDurableState(t, core.LatchRelaySession, core.SessionStateClosing, "")
	generation, err := store.LoadSuspendGeneration(core.LatchRelaySession)
	requireNoError(t, err)
	if generation != nil {
		t.Fatalf("suspend generation = %v", generation)
	}
	requireNoError(t, os.Remove(fault))
	requireNoError(t, attempt.recordRestart(errors.New("stop was cancelled"), core.ProcessExecutor{}))
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		core.LatchRelaySession,
		core.ProcessExecutor{},
		&channels.Control,
		&core.SuspendConsent{},
		func(context.Context) error { panic("cancelled suspend entered child cascade") },
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the cancelled suspend recovered")
	if !strings.Contains(lifecycleCLossyChain(err), "stop was cancelled") {
		t.Fatal(lifecycleCLossyChain(err))
	}
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the worker was not started again: %v", err)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the checkout is gone: %v", err)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
}

// The cancellation a probe of the retained container reports. Rust:
// `ProbeCancellation`, declared in
// `cancelled_container_suspend_probe_records_rollback_for_recovery`.
type cancelledContainerProbeCancellation int

const (
	cancelledContainerProbeAtExistence cancelledContainerProbeCancellation = iota
	cancelledContainerProbeAtReadmission
	cancelledContainerProbeShutdown
)

// Rust: `InterruptedProbe`, declared in
// `cancelled_container_suspend_probe_records_rollback_for_recovery`.
type cancelledContainerInterruptedProbe struct {
	core.CommandExecutorDefaults
	interrupted       atomic.Bool
	cancellation      cancelledContainerProbeCancellation
	admissionReleased atomic.Bool
}

func (p *cancelledContainerInterruptedProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	// Once cancelled, every command must run on the shutdown-only view.
	if command.IsShutdownOnly() {
		return core.ProcessExecutor{}.Execute(command)
	}
	if command.Purpose == "check for Mjolnir session container" &&
		p.cancellation != cancelledContainerProbeAtReadmission {
		if !p.admissionReleased.Load() {
			panic("assertion failed: self.admission_released.load(Ordering::SeqCst)")
		}
		if p.interrupted.Swap(true) {
			panic("assertion failed: !self.interrupted.swap(true, Ordering::SeqCst)")
		}
		return core.CommandOutput{}, errors.New("container existence check interrupted")
	}
	if p.CancellationRequested() {
		panic("assertion failed: !self.cancellation_requested()")
	}
	return core.ProcessExecutor{}.Execute(command)
}

func (p *cancelledContainerInterruptedProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *cancelledContainerInterruptedProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.ExecuteCleanup(command)
}

func (p *cancelledContainerInterruptedProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *cancelledContainerInterruptedProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !(command.IsShutdownOnly() || !p.CancellationRequested()) {
		panic("assertion failed: command.is_shutdown_only() || !self.cancellation_requested()")
	}
	return core.ProcessExecutor{}.ExecuteWithStdinWithoutDeadline(command, input)
}

func (p *cancelledContainerInterruptedProbe) CancellationRequested() bool {
	return p.interrupted.Load()
}

func (p *cancelledContainerInterruptedProbe) CancellationRequestedWithoutDeadline() bool {
	return p.CancellationRequested()
}

func (p *cancelledContainerInterruptedProbe) ShutdownInterrupted() bool {
	return p.cancellation == cancelledContainerProbeShutdown && p.CancellationRequested()
}

func (p *cancelledContainerInterruptedProbe) BeginResumableWork() error {
	if p.admissionReleased.Swap(true) {
		panic("assertion failed: !self.admission_released.swap(true, Ordering::SeqCst)")
	}
	return nil
}

func (p *cancelledContainerInterruptedProbe) EndResumableWork(string) error {
	if !p.admissionReleased.Swap(false) {
		panic("assertion failed: self.admission_released.swap(false, Ordering::SeqCst)")
	}
	if p.cancellation == cancelledContainerProbeAtReadmission {
		if p.interrupted.Swap(true) {
			panic("assertion failed: !self.interrupted.swap(true, Ordering::SeqCst)")
		}
	}
	return nil
}

func (p *cancelledContainerInterruptedProbe) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func TestCancelledContainerSuspendProbeRecordsRollbackForRecovery(t *testing.T) {
	const fixture = "MJ_CANCELLED_CONTAINER_SUSPEND_FIXTURE"
	const sessionID = "0123456789abcdef0123456789abcde5"

	root, isChild := os.LookupEnv(fixture)
	if !isChild {
		directory := t.TempDir()
		bin := filepath.Join(directory, "bin")
		requireNoError(t, os.Mkdir(bin, 0o777))
		containerName, err := core.ResourceName(sessionID)
		requireNoError(t, err)
		core.InstallFakeCommand(bin, "podman", strings.ReplaceAll(`set -eu
root=$MJ_CANCELLED_CONTAINER_SUSPEND_FIXTURE
cd "$root"
case "$1 $2" in
    # The existence check lists the engine's containers; the container is present.
    "container ls")
        if [ -f unreachable ]; then
            echo "container storage unreachable" >&2
            exit 125
        fi
        echo "fakeid CONTAINER_NAME"
        ;;
    "container inspect") cat inspect.json ;;
    "exec -i")
        shift 3
        case "$1 $2" in
            "sh -c")
                script=$(printf '%s' "$3" | sed 's|/var/lib/hel/workers/|workers/|g')
                # Keep the script's $0 and positional arguments, mapping the
                # worker root they name the same way.
                shift 3
                for argument do
                    set -- "$@" "$(printf '%s' "$argument" | sed 's|/var/lib/hel/workers/|workers/|g')"
                    shift
                done
                exec sh -c "$script" "$@"
                ;;
            "rm -f")
                shift 3
                for path do
                    rm -f -- "workers/${path#/var/lib/hel/workers/}"
                done
                ;;
            *) echo "unexpected container exec: $*" >&2; exit 125 ;;
        esac
        ;;
    *) echo "unexpected podman command: $*" >&2; exit 125 ;;
esac
`, "CONTAINER_NAME", containerName))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			IsolatedStore(directory).
			Env(fixture, directory).
			Env("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH")))
		return
	}

	installIsolatedWriter(t)
	ctx := t.Context()
	controller := StoppedPodmanCleanupController(sessionID)
	session := controller.State.Sessions.IndexMut(sessionID)
	session.State = core.SessionStateClosing
	checkout := filepath.Join(root, "checkout")
	requireNoError(t, os.Mkdir(checkout, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "retained"), []byte("uncheckpointed changes\n"), 0o666))
	session.ProjectDirectory = &checkout
	target := session.Target
	PersistControllerFixture(&controller)
	consent := core.SuspendConsent{}
	requireNoError(t, store.SaveSuspensionIntent(controller.State.Sessions.Index(sessionID), nil, &consent))
	inspect, err := json.Marshal([]any{map[string]any{
		"Config": map[string]any{"Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": sessionID}},
		"State":  map[string]any{"Status": "running"},
	}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "inspect.json"), inspect, 0o666))

	workerRoot := filepath.Join(root, "workers", sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	admission := store.SessionAdmission(sessionID)
	newProbe := func(cancellation cancelledContainerProbeCancellation) *cancelledContainerInterruptedProbe {
		return &cancelledContainerInterruptedProbe{cancellation: cancellation}
	}
	interruptProbe := func(controller *Controller, cancellation cancelledContainerProbeCancellation) error {
		probe := newProbe(cancellation)
		outcome := controller.ensureSuspendTargetRunning(ctx, &admission, sessionID, probe)
		if !probe.CancellationRequested() {
			t.Fatalf("%v", outcome)
		}
		if probe.admissionReleased.Load() {
			t.Fatal("the probe's admission was not taken back")
		}
		lifecycleCRequireAbsent(t, filepath.Join(workerRoot, core.WorkerSuspendRequest), "the suspend request")
		return outcome
	}

	attempt, err := originDeltaSuspendLoad(&controller, sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true))
	accepted := lifecycleCAcceptedOperation(t, workerRoot)
	requireNoError(t, interruptProbe(&controller, cancelledContainerProbeAtExistence))
	requireNoError(t, interruptProbe(&controller, cancelledContainerProbeAtReadmission))
	shutdown := lifecycleCError(t, interruptProbe(&controller, cancelledContainerProbeShutdown), "the shutdown-interrupted probe recovered")
	unreachable := filepath.Join(root, "unreachable")
	requireNoError(t, os.WriteFile(unreachable, []byte{}, 0o666))
	failedRetry := lifecycleCError(t, interruptProbe(&controller, cancelledContainerProbeAtExistence), "the probe of an unreachable engine recovered")
	requireNoError(t, os.Remove(unreachable))
	if !strings.Contains(lifecycleCLossyChain(shutdown), "container existence check interrupted") {
		t.Fatal(lifecycleCLossyChain(shutdown))
	}
	if !strings.Contains(lifecycleCLossyChain(failedRetry), "container storage unreachable") {
		t.Fatal(lifecycleCLossyChain(failedRetry))
	}
	for _, err := range []error{shutdown, failedRetry} {
		lifecycleCRequireSuspendPending(t, err)
	}
	lifecycleCRequireAbsent(t, filepath.Join(workerRoot, core.WorkerSuspendRestart), "the restart record")
	stillAccepted, present, err := core.WorkerSuspendRead[core.AcceptedSuspend](workerRoot, core.WorkerSuspendAccepted)
	requireNoError(t, err)
	if !present || stillAccepted.Operation() != accepted {
		t.Fatalf("accepted = %v, %v; want %q", stillAccepted, present, accepted)
	}

	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	// Rollback belongs to the same managed recovery call that saw the
	// interrupted probe. It also honors a reason already in durable storage.
	for _, priorReason := range []*string{nil, ctlStr("cancelled by the first suspend operation")} {
		if priorReason != nil {
			session := controller.State.Sessions.IndexMut(sessionID)
			session.State = core.SessionStateClosing
			requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
			requireNoError(t, attempt.accept(core.ProcessExecutor{}, true))
			reason := *priorReason
			requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRestart, core.SuspendReceipt{
				Operation: lifecycleCAcceptedOperation(t, workerRoot),
				Error:     &reason,
			}))
		}
		probe := newProbe(cancelledContainerProbeAtExistence)
		_, err := controller.RecoverInterruptedCloseManaged(
			ctx,
			&admission,
			sessionID,
			probe,
			&manager.Control,
			&consent,
			func(context.Context) error { panic("cancelled suspend entered teardown") },
			SuspendSettlementSuspend,
		)
		err = lifecycleCError(t, err, "the cancelled container suspend recovered")
		if !probe.CancellationRequested() {
			t.Fatal("the probe was never cancelled")
		}
		if probe.admissionReleased.Load() {
			t.Fatal("the probe's admission was not taken back")
		}
		expected := "operation cancelled before parked capture"
		if priorReason != nil {
			expected = *priorReason
		}
		if !strings.Contains(lifecycleCLossyChain(err), expected) {
			t.Fatal(lifecycleCLossyChain(err))
		}
		record := lifecycleCRequireDurableState(t, sessionID, core.SessionStateParked, lifecycleCLossyChain(err))
		if !reflect.DeepEqual(record.Target, target) {
			t.Fatalf("target = %v, want %v", record.Target, target)
		}
		for _, marker := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerSuspendRestart} {
			lifecycleCRequireAbsent(t, filepath.Join(workerRoot, marker), marker)
		}
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	retained, err := os.ReadFile(filepath.Join(checkout, "retained"))
	requireNoError(t, err)
	if string(retained) != "uncheckpointed changes\n" {
		t.Fatalf("retained = %q", retained)
	}
}

func TestInterruptedSuspendHonorsDeadWorkersRefusalReceipt(t *testing.T) {
	skipLocalBareOnWindows(t)
	const sessionID = "refused-dead-suspend"
	const refusal = "checkout was still held when the original worker stopped"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	controller, workerRoot := interruptedLocalSuspendFixture(t, directory, sessionID)
	origin, checkout := initManagedCloneWithOrigin(t, directory, sessionID)
	attachLocalManagedClone(controller.State.Sessions.IndexMut(sessionID), checkout, origin)
	PersistControllerFixture(&controller)
	operation := "origin-delta-suspend-refused"
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, operation))
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	consent := core.SuspendConsent{}
	requireNoError(t, store.SaveSuspensionIntent(controller.State.Sessions.Index(sessionID), nil, &consent))
	teardown := BeforeClose(func(context.Context) error { panic("cancelled suspend entered teardown") })

	// Cancellation during the initial live-worker check is before REQUEST.
	// Only the controller can persist the cancellation in this phase.
	startup := &cancelOnWorkerProbe{}
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		startup,
		&manager.Control,
		&consent,
		teardown,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the cancelled suspend recovered")
	reason := lifecycleCReasonPointer(err)
	if reason == nil || *reason != sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("reason = %v: %s", reason, lifecycleCLossyChain(err))
	}
	if !startup.CancellationRequested() {
		t.Fatal("the worker probe was never cancelled")
	}
	lifecycleCRequireReceiptError(t, lifecycleCReadReceipt(t, workerRoot, core.WorkerSuspendRestart), operation, "suspend was cancelled")
	lifecycleCRequireAbsent(t, filepath.Join(workerRoot, core.WorkerSuspendRequest), "the suspend request")
	_, err = controller.RecordFailedClose(sessionID, "cancelled suspend is pending", reason)
	requireNoError(t, err)
	lifecycleCRequireDurableState(t, sessionID, core.SessionStateClosing, "")
	closingConsent, err := store.LoadClosingConsent(sessionID)
	requireNoError(t, err)
	if closingConsent == nil || !reflect.DeepEqual(*closingConsent, consent) {
		t.Fatalf("closing consent = %v", closingConsent)
	}
	requireNoError(t, os.Remove(filepath.Join(workerRoot, core.WorkerSuspendRestart)))

	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{
		Operation:     operation,
		Worker:        core.WorkerIdentity{Pid: uint32(os.Getpid()), Start: 0},
		Checkout:      checkout,
		ChildSessions: []string{},
	}))
	cancelledFlag := &atomic.Bool{}
	cancelledFlag.Store(true)
	cancelled := core.NewCancellableProcessExecutor(cancelledFlag)
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		cancelled,
		&manager.Control,
		&core.SuspendConsent{},
		teardown,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the cancelled suspend with a request recovered")
	if !strings.Contains(lifecycleCLossyChain(err), "suspend was cancelled") {
		t.Fatal(lifecycleCLossyChain(err))
	}
	lifecycleCRequireReceiptError(t, lifecycleCReadReceipt(t, workerRoot, core.WorkerSuspendRestart), operation, "suspend was cancelled")
	requireNoError(t, os.Remove(filepath.Join(workerRoot, core.WorkerSuspendRestart)))

	refused := refusal
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendReceipt, core.SuspendReceipt{
		Operation: operation,
		Error:     &refused,
	}))

	// An empty worker root has no lock holder. The fixture leaves the launch
	// profile absent so rollback records its durable intent before booting.
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		core.ProcessExecutor{},
		&manager.Control,
		&core.SuspendConsent{},
		func(context.Context) error { panic("refused suspend entered teardown") },
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the refused suspend recovered")
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	refusalOf, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("the error is not a refusal: %s", lifecycleCLossyChain(err))
	}
	if refusalOf.Message() != refusal {
		t.Fatalf("refusal = %q", refusalOf.Message())
	}
	lifecycleCRequireReceiptError(t, lifecycleCReadReceipt(t, workerRoot, core.WorkerSuspendRestart), operation, refusal)
	if info, err := os.Stat(checkout); err != nil || !info.IsDir() {
		t.Fatalf("the checkout is not a directory: %v", err)
	}
}

func TestFailedMoveKeepLookupRecoversTheAcceptedSuspend(t *testing.T) {
	lifecycleCRequireLinux(t)
	name := "failed_move_keep_lookup_recovers_the_accepted_suspend"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	origin, clone := initManagedCloneWithOrigin(t, directory, name)
	workerRoot := filepath.Join(directory, "workers", name)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	operation := "origin-delta-suspend-test"
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, operation))
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{
		Operation:     operation,
		Worker:        core.WorkerIdentity{Pid: ^uint32(0), Start: 0},
		Checkout:      clone,
		ChildSessions: []string{},
	}))
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendReceipt, core.SuspendReceipt{
		Operation: operation,
		Error:     nil,
	}))

	session := store.CheckpointTestSession(name)
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	attachLocalManagedClone(&session, clone, origin)
	moveOperation := SourceRecoveryOperation(&session)
	controller := lifecycleCController(core.DefaultConfig(), name, session)
	PersistControllerFixture(&controller)
	// The worker already stopped. The retained checkout can disappear before
	// the resumed Move resolves its source keep path.
	requireNoError(t, os.Rename(clone, filepath.Join(directory, "unavailable-checkout")))
	admission := store.SessionAdmission(name)
	_, err := controller.suspendSessionControlledWithManager(
		ctx,
		&admission,
		name,
		core.ProcessExecutor{},
		nil,
		&struct {
			V0 *core.MoveOperation
			V1 *core.MovePreparation
		}{V0: &moveOperation, V1: nil},
		SourceTargetDispositionRetainForInPlaceSwap,
		checkpointExportPolicyOriginDelta,
		&core.SuspendConsent{},
		nil,
		nil,
		latchExclusivityInterrupt,
		nil,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the Move suspend resolved a missing checkout")
	errorText := lifecycleCLossyChain(err)
	lookupError := fmt.Sprintf("resolve checkout %s", clone)
	if !strings.Contains(errorText, lookupError) {
		t.Fatal(errorText)
	}
	restart, present, err := core.WorkerSuspendRead[core.SuspendReceipt](workerRoot, core.WorkerSuspendRestart)
	requireNoError(t, err)
	if !present {
		t.Fatal("the accepted suspend must durably request a restart")
	}
	if restart.Operation != operation {
		t.Fatalf("restart operation = %q", restart.Operation)
	}
	if restart.Error == nil || !strings.Contains(*restart.Error, lookupError) {
		t.Fatalf("restart error = %v", restart.Error)
	}
	// This fixture has no installed worker to restart. Its Closing state must
	// survive so the durable restart can be retried, instead of claiming Running.
	stored, err := store.LoadSessionRecord(name)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("no stored record")
	}
	if stored.State != core.SessionStateClosing {
		t.Fatalf("stored state = %v", stored.State)
	}
	if got := controller.State.Sessions.Index(name).State; got != core.SessionStateClosing {
		t.Fatalf("state = %v", got)
	}
}
