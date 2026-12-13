package workerstaging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func launchFenceCommand(locator *core.TargetsTargetLocator, executable string, args ...string) core.CommandSpec {
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		if windows.Local() {
			return core.NewCommandSpec(executable, append([]string{"worker"}, args...))
		}
		return targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, windows.SSH, executable, args)
	}
	return core.LocatorCommand(core.SshTrafficClassControl, locator, append([]string{executable, "worker"}, args...))
}

// ReadLaunchFence reads the target's current launch state. executable is the
// already-verified current worker, which may still be the private staging
// binary when the installed worker predates this protocol.
func ReadLaunchFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string) (worker.LaunchRecord, error) {
	var record worker.LaunchRecord
	output, err := targets.ExecuteChecked(executor, launchFenceCommand(locator, executable, "read-launch", "--root", root))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(output.Stdout, &record); err != nil {
		return record, fmt.Errorf("decode target launch state: %w", err)
	}
	return record, nil
}

// InstalledWorkerBuildID reads the build identity of the executable used for launch.
func InstalledWorkerBuildID(executor core.CommandExecutor, locator *core.TargetsTargetLocator, executable string) (string, error) {
	output, err := targets.ExecuteChecked(executor, launchFenceCommand(locator, executable, "build-id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output.Stdout)), nil
}

// RevokeLaunchFence fences a previously observed target launch revision.
func RevokeLaunchFence(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string, previous worker.LaunchRecord) (worker.LaunchResult, error) {
	if err := verifyLaunchPlacement(ctx, owner, locator, root); err != nil {
		return "", err
	}
	output, err := targets.ExecuteChecked(executor, launchFenceCommand(locator, executable, "revoke-launch", "--root", root,
		"--expected-revision", strconv.FormatUint(previous.Revision, 10), "--expected-state", string(previous.State), "--operation-id", previous.OperationID))
	if err != nil {
		return "", err
	}
	result := worker.LaunchResult(strings.TrimSpace(string(output.Stdout)))
	switch result {
	case worker.LaunchDidRevoke, worker.LaunchOccupied, worker.LaunchAlreadyAccepted, worker.LaunchAlreadyRevoked, worker.LaunchUnexpectedRevision:
		return result, nil
	default:
		return "", fmt.Errorf("unknown launch revocation result %q", result)
	}
}

// FenceDeadWorker prevents an observed-dead launch from starting after its
// durable intent is settled. Occupied or changed state must be observed again.
func FenceDeadWorker(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) error {
	executable, runner, err := fenceControlWorker(executor, locator, owner.SessionID(), root)
	if err != nil {
		return err
	}
	var record worker.LaunchRecord
	if runner == nil {
		record, err = ReadLaunchFence(executor, locator, root, executable)
	} else {
		var output core.CommandOutput
		output, err = runner.Run([]string{"read-launch", "--root", root})
		if err == nil && output.Status != 0 {
			err = fmt.Errorf("read target launch state: %s", output.Stderr)
		}
		if err == nil {
			err = json.Unmarshal(output.Stdout, &record)
		}
	}
	if err != nil {
		return err
	}
	// Before the first fenced publication there is no pending fenced worker.
	// Recovery of an older build's unfinished boot is handled separately.
	if record.State == "" && record.Revision == 0 {
		return nil
	}
	var result worker.LaunchResult
	if runner == nil {
		result, err = RevokeLaunchFence(ctx, owner, executor, locator, root, executable, record)
	} else {
		if err = verifyLaunchPlacement(ctx, owner, locator, root); err != nil {
			return err
		}
		var output core.CommandOutput
		output, err = runner.Run([]string{"revoke-launch", "--root", root, "--expected-revision", strconv.FormatUint(record.Revision, 10), "--expected-state", string(record.State), "--operation-id", record.OperationID})
		if err == nil && output.Status != 0 {
			err = fmt.Errorf("revoke target launch: %s", output.Stderr)
		}
		result = worker.LaunchResult(strings.TrimSpace(string(output.Stdout)))
	}
	if err != nil {
		return err
	}
	switch result {
	case worker.LaunchDidRevoke, worker.LaunchAlreadyRevoked, worker.LaunchAlreadyAccepted:
		return nil
	default:
		return fmt.Errorf("worker launch cannot be settled as dead: %s", result)
	}
}

func fenceControlWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, root string) (string, *WindowsStoreRunner, error) {
	executable := root + "/hel"
	windows, isWindows := targets.WindowsTargetOf(locator)
	if isWindows {
		executable = targets.WindowsWorkerBinary(root)
	}
	build, err := InstalledWorkerBuildID(executor, locator, executable)
	var runner *WindowsStoreRunner
	if err != nil || build != core.WorkerBuildID() {
		if isWindows && !windows.Local() {
			runner, err = NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
		} else {
			err = (ControlWorker{}).StageControlWorker(executor, locator, sessionID, root)
			executable = targets.ControlWorkerPath(root)
		}
		if err != nil {
			return "", nil, err
		}
	}
	return executable, runner, nil
}

// ResetWorkerRoot runs the reset as one operation under the target's root lock.
func ResetWorkerRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, root, mode, profile string) error {
	executable, runner, err := fenceControlWorker(executor, locator, sessionID, root)
	if err != nil {
		return err
	}
	args := []string{"reset-root", "--root", root, "--mode", mode}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	var output core.CommandOutput
	if runner != nil {
		output, err = runner.Run(args)
	} else {
		output, err = targets.ExecuteChecked(executor, launchFenceCommand(locator, executable, args...))
	}
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("reset worker root: %s", output.Stderr)
	}
	if worker.LaunchResult(strings.TrimSpace(string(output.Stdout))) != worker.LaunchDidRevoke {
		return fmt.Errorf("reset worker root: %s", strings.TrimSpace(string(output.Stdout)))
	}
	return nil
}

// PublishLaunchFence asks the target to compare and publish under its root lock.
func PublishLaunchFence(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string, previous worker.LaunchRecord, operationID, buildID string, settings []byte) (worker.LaunchResult, error) {
	// The target stores only the current ID. Its revision rejects delayed
	// requests; the session owner must also refuse a fresh request for an
	// intent that has already been retired or replaced.
	if err := verifyLaunchPlacement(ctx, owner, locator, root); err != nil {
		return "", err
	}
	if err := store.RecordWorkerRestartBuild(ctx, owner.SessionID(), operationID, buildID); err != nil {
		return "", err
	}
	digest := sha256.Sum256(settings)
	args := []string{"publish-launch", "--root", root,
		"--expected-revision", strconv.FormatUint(previous.Revision, 10), "--expected-state", string(previous.State),
		"--operation-id", operationID, "--build-id", buildID, "--settings-digest", hex.EncodeToString(digest[:])}
	command := launchFenceCommand(locator, executable, args...).WithSensitiveStdin(settings)
	output, err := executor.ExecuteWithStdin(&command, bytes.NewReader(settings))
	if err != nil {
		return "", err
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return "", err
	}
	result := worker.LaunchResult(strings.TrimSpace(string(output.Stdout)))
	switch result {
	case worker.LaunchPublished, worker.LaunchOccupied, worker.LaunchAlreadyAccepted, worker.LaunchAlreadyRevoked, worker.LaunchUnexpectedRevision, worker.LaunchNeedsRevocation:
		return result, nil
	default:
		return "", fmt.Errorf("unknown launch publication result %q", result)
	}
}

func verifyLaunchPlacement(ctx context.Context, owner *store.WorkerPermit, locator *core.TargetsTargetLocator, root string) error {
	current, err := store.Require(ctx, owner.SessionID())
	if err != nil {
		return err
	}
	if current.OperationID() != owner.OperationID() {
		return errors.New("worker lifecycle owner changed")
	}
	selectedRoot, err := core.WorkerRoot(locator, owner.SessionID())
	if err != nil {
		return err
	}
	if selectedRoot != root {
		return fmt.Errorf("worker owner does not cover launch root %s", root)
	}
	session, err := store.ReadDurableSessionRecord(owner.SessionID())
	if err != nil {
		return err
	}
	if session == nil || session.Target == nil {
		return fmt.Errorf("session %s has no worker placement", owner.SessionID())
	}
	if err := owner.VerifyTarget(session.Target); err != nil {
		return err
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	backend, err := targets.BackendLocator(session.Target, session, &config)
	if err != nil {
		return err
	}
	if !backend.Equal(*locator) {
		return errors.New("worker launch does not match its admitted placement")
	}
	return nil
}

// ExpectedWorkerLaunchID identifies the durable launch, falling back to the
// accepted target record after the restart intent has been retired.
func ExpectedWorkerLaunchID(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, sessionID string) (string, error) {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return "", err
	}
	if intent != nil {
		return intent.OperationID, nil
	}
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	record, err := ReadLaunchFence(executor, locator, root, executable)
	if err != nil {
		return "", err
	}
	if record.State != worker.LaunchAccepted {
		return "", nil
	}
	return record.OperationID, nil
}

// KeepLaunchEvidence discards records not written by the expected launch.
func (p *WorkerProbe) KeepLaunchEvidence(id string) {
	if p.Startup != nil && (id == "" || p.Startup.LaunchID != id) {
		p.Startup = nil
	}
	if p.Exit != nil && (id == "" || p.Exit.LaunchID != id) {
		p.Exit = nil
	}
}
