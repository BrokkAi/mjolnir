//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsMissingInstalledWorkerCannotSettleStartupFailure(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_WINDOWS_MISSING_FENCE_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorSshBare{Host: "windows-test", Workspace: "workspace/" + id}
	session.Target = target
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	root := `C:\workers\session`
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows-test", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, LaunchRoot: root, LaunchLocator: locator}
	executor := &ctExecutor{}
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		switch cmd.Purpose {
		case "inspect worker launch state":
			return core.CommandOutput{}, nil
		case "check for an installed worker":
			// where.exe finds no hel.exe in the root.
			return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
		}
		// What the host answers for a command whose program is missing.
		return core.CommandOutput{Status: 1}, nil
	}
	if _, err := workerstaging.ExpectedWorkerLaunchID(executor, &locator, root, id); err == nil {
		t.Fatal("missing worker identified a launch")
	}
	intent := store.WorkerRestartIntent{OperationID: "pending", Target: target}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "seed pending launch", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, store.BeginWorkerRestart(ctx, id, &intent)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "settle failed startup", executor, func(ctx context.Context) (struct{}, error) {
		_, err := settleStartupFailure(ctx, &plan, id, executor, &core.WorkerHarnessStartupFailure{Message: "failure"}, session.State, "", startupDirectoryProbe{})
		return struct{}{}, err
	})
	var required *launchfence.WorkerInstallRequired
	if !errors.As(err, &required) {
		t.Fatalf("settlement error = %v", err)
	}
	remaining, err := store.LoadWorkerRestart(id)
	if err != nil || remaining == nil || remaining.OperationID != intent.OperationID {
		t.Fatalf("pending intent after failed settlement = %+v, %v", remaining, err)
	}
}

func TestRecoveryFencesWithPreparedWorkerWhenInstalledWorkerMissing(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_PREPARED_FENCE_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	root := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	record := worker.LaunchRecord{Revision: 4, State: worker.LaunchPending, OperationID: "old"}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
	prepared := filepath.Join(root, "hel.prepared-test")
	var commands []string
	executor := &ctExecutor{}
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(cmd.Args, " ")
		if cmd.Program == filepath.Join(root, "hel") {
			commands = append(commands, "installed")
			return core.CommandOutput{}, core.ProgramNotFoundError{Err: os.ErrNotExist}
		}
		if cmd.Program != prepared {
			return core.CommandOutput{}, fmt.Errorf("unexpected executable %s", cmd.Program)
		}
		if strings.Contains(args, "read-launch") {
			commands = append(commands, "read")
			return core.CommandOutput{Stdout: body}, nil
		}
		if strings.Contains(args, "revoke-launch") {
			commands = append(commands, "revoke")
			return core.CommandOutput{Stdout: []byte(worker.LaunchDidRevoke)}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected command %s", args)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "fence prepared worker", executor, func(ctx context.Context) (struct{}, error) {
		owner, err := store.Require(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, workerstaging.FenceDeadWorkerWithPrepared(ctx, owner, executor, &locator, root, prepared)
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(commands, ",") != "installed,read,revoke" {
		t.Fatalf("commands = %v", commands)
	}
}

func TestRecoveryRevokesBeforeSettlingDeadIntent(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_DEAD_FENCE_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), id)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, LaunchRoot: root, LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}}
	record := worker.LaunchRecord{Revision: 4, State: worker.LaunchPending, OperationID: "worker-owner-original"}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), body, 0600); err != nil {
		t.Fatal(err)
	}
	var revoked bool
	executor := &ctExecutor{}
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, "read-launch") {
			body, err := json.Marshal(record)
			return core.CommandOutput{Stdout: body}, err
		}
		if strings.Contains(args, "revoke-launch") {
			intent, err := store.LoadWorkerRestart(id)
			if err != nil {
				return core.CommandOutput{}, err
			}
			if intent == nil || intent.OperationID != record.OperationID {
				return core.CommandOutput{}, fmt.Errorf("intent settled before revocation: %+v", intent)
			}
			if !strings.Contains(args, "--expected-revision 4") {
				return core.CommandOutput{}, fmt.Errorf("wrong revision: %s", args)
			}
			revoked = true
			return core.CommandOutput{Stdout: []byte(worker.LaunchDidRevoke)}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected command %s", args)
	}
	ctx := context.Background()
	_, err = store.WorkerTestRunBlocking(ctx, id, "seed dead restart", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, store.BeginWorkerRestart(ctx, id, &store.WorkerRestartIntent{OperationID: record.OperationID, Target: session.Target})
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.WorkerTestRunBlocking(ctx, id, "recover dead restart", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, restartOwnedWorkerWithPrepared(ctx, &plan, &id, executor, true, windowsRecoveryBinaryNotPrepared, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "requires an owner and launch settings") {
		t.Fatalf("recovery error = %v", err)
	}
	if !revoked {
		t.Fatal("dead launch was not revoked")
	}
	intent, err := store.LoadWorkerRestart(id)
	if err != nil {
		t.Fatal(err)
	}
	if intent == nil || intent.OperationID == record.OperationID {
		t.Fatalf("dead intent was not replaced: %+v", intent)
	}
}

func TestRecoveryMissingInstalledWorkerRevokesBeforePromoteAndStart(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_MISSING_INSTALLED_FULL_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, workerstaging.StampedWorker([]byte("fixture worker")), 0700); err != nil {
		t.Fatal(err)
	}
	prepared, err := workerstaging.StageWorkerBinaryForUpgrade(core.ProcessExecutor{}, &locator, id, workerstaging.WorkerInstallHost{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	preparedPath, err := prepared.Executable()
	if err != nil {
		t.Fatal(err)
	}
	record := worker.LaunchRecord{Revision: 4, State: worker.LaunchPending, OperationID: "old"}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), body, 0600); err != nil {
		t.Fatal(err)
	}
	executor := newFencedRestartExecutor(false)
	executor.record = record
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(cmd.Args, " ")
		switch {
		case strings.Contains(args, "finish-cutover"):
			executor.commands = append(executor.commands, "settle")
			return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
		case strings.Contains(args, "read-launch"):
			if cmd.Program == filepath.Join(root, "hel") {
				if _, err := os.Stat(cmd.Program); os.IsNotExist(err) {
					executor.commands = append(executor.commands, "missing")
					return core.CommandOutput{}, core.ProgramNotFoundError{Err: os.ErrNotExist}
				}
			} else if cmd.Program != preparedPath {
				return core.CommandOutput{}, fmt.Errorf("unexpected reader: %s", cmd.Program)
			}
			executor.commands = append(executor.commands, "read")
			body, err := json.Marshal(executor.record)
			return core.CommandOutput{Stdout: body}, err
		case strings.Contains(args, "revoke-launch"):
			if cmd.Program != preparedPath {
				return core.CommandOutput{}, fmt.Errorf("revoked using %s", cmd.Program)
			}
			executor.commands = append(executor.commands, "revoke")
			executor.record.State = worker.LaunchRevoked
			return core.CommandOutput{Stdout: []byte(worker.LaunchDidRevoke)}, nil
		case cmd.Purpose == "install the prepared Mjolnir worker":
			executor.commands = append(executor.commands, "promote")
			return (core.ProcessExecutor{}).Execute(cmd)
		case strings.Contains(args, "build-id"):
			executor.commands = append(executor.commands, "build-id")
			return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
		case cmd.Purpose == "start detached Mjolnir worker":
			if !strings.Contains(args, executor.record.OperationID) {
				return core.CommandOutput{}, fmt.Errorf("wrong start identity: %s", args)
			}
			executor.commands = append(executor.commands, "start")
			return core.CommandOutput{}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %s %v", cmd.Program, cmd.Args)
		}
	}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, LaunchRoot: root, LaunchLocator: locator, LaunchRefresh: &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte("{}")}}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "recover with prepared worker", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, restartOwnedWorkerWithPrepared(ctx, &plan, &id, executor, true, windowsRecoveryBinaryNotPrepared, prepared)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(executor.commands, ","); got != "missing,read,revoke,promote,build-id,read,publish-launch,read,settle,read,start" {
		t.Fatalf("commands = %s", got)
	}
}

type missingRecoveryExecutor struct {
	core.CancellableProcessExecutor
	root     string
	record   worker.LaunchRecord
	commands []string
}

func (e *missingRecoveryExecutor) writeRecord() error {
	b, err := json.Marshal(e.record)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(e.root, core.WorkerLaunchStateFile), b, 0600)
}
func (e *missingRecoveryExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(cmd.Args, " ")
	switch {
	case strings.Contains(args, "finish-cutover"):
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	case cmd.Program == "probe":
		return core.CommandOutput{Stdout: []byte("dead")}, nil
	case strings.Contains(args, "read-launch"):
		if cmd.Program == filepath.Join(e.root, "hel") {
			if _, err := os.Stat(cmd.Program); os.IsNotExist(err) {
				e.commands = append(e.commands, "missing")
				return core.CommandOutput{}, core.ProgramNotFoundError{Err: os.ErrNotExist}
			}
		}
		e.commands = append(e.commands, "read")
		b, err := json.Marshal(e.record)
		return core.CommandOutput{Stdout: b}, err
	case strings.Contains(args, "revoke-launch"):
		if !strings.Contains(cmd.Program, "hel.prepared-") {
			return core.CommandOutput{}, fmt.Errorf("wrong revoke executable %s", cmd.Program)
		}
		e.commands = append(e.commands, "revoke")
		e.record.State = worker.LaunchRevoked
		return core.CommandOutput{Stdout: []byte(worker.LaunchDidRevoke)}, e.writeRecord()
	case cmd.Purpose == "install the prepared Mjolnir worker":
		e.commands = append(e.commands, "promote")
		return e.CancellableProcessExecutor.Execute(cmd)
	case strings.Contains(args, "build-id"):
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	case cmd.Purpose == "start detached Mjolnir worker":
		e.commands = append(e.commands, "start")
		return core.CommandOutput{}, nil
	default:
		return e.CancellableProcessExecutor.Execute(cmd)
	}
}
func (e *missingRecoveryExecutor) ExecuteWithStdin(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !strings.Contains(strings.Join(cmd.Args, " "), "publish-launch") {
		return e.CancellableProcessExecutor.ExecuteWithStdin(cmd, input)
	}
	_, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	intent, err := store.LoadWorkerRestart(core.LeasedRelaySession)
	if err != nil || intent == nil {
		return core.CommandOutput{}, fmt.Errorf("missing intent: %v", err)
	}
	e.commands = append(e.commands, "publish")
	e.record = worker.LaunchRecord{Revision: 5, OperationID: intent.OperationID, State: worker.LaunchPending, BuildID: core.WorkerBuildID(), BootInputs: e.root + "/boot"}
	return core.CommandOutput{Stdout: []byte("published")}, e.writeRecord()
}

func TestRecoveryAwaitingReadinessPreparesMissingPOSIXWorker(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_MISSING_AWAITING_RECOVERY") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, workerstaging.StampedWorker([]byte("fixture")), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	record := worker.LaunchRecord{Revision: 4, State: worker.LaunchPending, OperationID: "old", BuildID: core.WorkerBuildID(), BootInputs: root + "/old-boot"}
	fixture := &missingRecoveryExecutor{root: root, record: record}
	if err := fixture.writeRecord(); err != nil {
		t.Fatal(err)
	}
	intent := store.WorkerRestartIntent{OperationID: record.OperationID, Target: session.Target, DesiredBuild: core.WorkerBuildID()}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "seed recovery", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
		if err := store.BeginWorkerRestart(ctx, id, &intent); err != nil {
			return struct{}{}, err
		}
		if err := store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseSwapping); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseAwaitingReadiness)
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := probeAndRestartPlan()
	plan.SourceTarget = session.Target
	plan.LaunchRoot = root
	plan.LaunchLocator = locator
	plan.BinaryRefresh = sessiontypes.WorkerBinaryRefreshDeferred{Refresh: sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("false", nil)}}
	plan.LaunchRefresh = &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte("{}")}
	outcome, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
		t.Fatalf("outcome=%+v err=%v commands=%v", outcome, err, fixture.commands)
	}
	got := strings.Join(fixture.commands, ",")
	if !strings.Contains(got, "missing,missing,read,read,revoke") || !strings.Contains(got, "promote") || !strings.Contains(got, "publish") || !strings.HasSuffix(got, "start") {
		t.Fatalf("commands=%s", got)
	}
}
