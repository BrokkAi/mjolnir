//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		if cmd.Purpose == "inspect worker launch state" {
			return core.CommandOutput{}, nil
		}
		return core.CommandOutput{}, os.ErrNotExist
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
		_, err := settleStartupFailure(ctx, &plan, id, executor, &core.WorkerHarnessStartupFailure{Message: "failure"}, session.State, "")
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
			return core.CommandOutput{}, os.ErrNotExist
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
