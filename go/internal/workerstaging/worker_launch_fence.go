package workerstaging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// ReadLaunchFence reads the target's current launch state. executable is the
// already-verified current worker, which may still be the private staging
// binary when the installed worker predates this protocol.
func ReadLaunchFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string) (worker.LaunchRecord, error) {
	var record worker.LaunchRecord
	output, err := targets.ExecuteChecked(executor, launchfence.Command(locator, executable, "read-launch", "--root", root))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(output.Stdout, &record); err != nil {
		return record, fmt.Errorf("decode target launch state: %w", err)
	}
	return record, nil
}

// SettleLaunchFence finishes interrupted control operations before a dispatch.
func SettleLaunchFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string) (worker.LaunchResult, error) {
	output, err := targets.ExecuteChecked(executor, launchfence.Command(locator, executable, "finish-cutover", "--root", root))
	if err != nil {
		return "", err
	}
	result := worker.LaunchResult(strings.TrimSpace(string(output.Stdout)))
	if result != worker.LaunchPublished && result != worker.LaunchOccupied {
		return "", fmt.Errorf("settle worker launch: %s", result)
	}
	return result, nil
}

// InstalledWorkerBuildID reads the build identity of the executable used for launch.
func InstalledWorkerBuildID(executor core.CommandExecutor, locator *core.TargetsTargetLocator, executable string) (string, error) {
	output, err := targets.ExecuteChecked(executor, launchfence.Command(locator, executable, "build-id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output.Stdout)), nil
}

// RevokeLaunchFence fences a previously observed target launch revision.
func RevokeLaunchFence(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string, previous worker.LaunchRecord) (worker.LaunchResult, error) {
	if err := VerifyLaunchPlacement(ctx, owner, locator, root); err != nil {
		return "", err
	}
	output, err := targets.ExecuteChecked(executor, launchfence.Command(locator, executable, "revoke-launch", "--root", root,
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

// ReadInstalledLaunchFence reports installed-worker capability for reset.
func ReadInstalledLaunchFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (worker.LaunchRecord, bool, error) {
	return launchfence.ReadInstalled(executor, locator, root)
}

// SettledWorkerRootLayout completes a recorded cutover before exposing its layout.
// prepared is an already staged current worker, when the operation has one.
func SettledWorkerRootLayout(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, prepared string) (core.WorkerRootLayout, error) {
	layout, err := launchfence.ReadLayout(executor, locator, root)
	if err != nil || !layout.RequireLaunchID {
		return layout, err
	}
	record, _, err := launchfence.ReadWorkerRootWithLayout(executor, locator, root, layout)
	var needsInstall *launchfence.WorkerInstallRequired
	installedUnavailable := errors.As(err, &needsInstall)
	if installedUnavailable && prepared != "" {
		record, err = ReadLaunchFence(executor, locator, root, prepared)
	}
	if err != nil {
		return core.WorkerRootLayout{}, err
	}
	if record.State != worker.LaunchCutover {
		return layout, nil
	}
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		result, err := worker.FinishCutover(root)
		if err != nil {
			return core.WorkerRootLayout{}, err
		}
		if result != worker.LaunchPublished {
			return core.WorkerRootLayout{}, fmt.Errorf("finish worker cutover: %s", result)
		}
		return layout, nil
	}
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	if installedUnavailable {
		executable = prepared
	}
	command := launchfence.Command(locator, executable, "finish-cutover", "--root", root).WithPurpose("finish worker cutover")
	output, err := executor.Execute(&command)
	unavailable := errors.Is(err, os.ErrNotExist)
	if err != nil && !unavailable {
		return core.WorkerRootLayout{}, err
	}
	if err == nil {
		diagnostic := strings.ToLower(string(output.Stderr))
		unavailable = (output.Status == 2 && (strings.Contains(diagnostic, "unrecognized subcommand") || strings.Contains(diagnostic, "unknown command"))) || (output.Status == 127 && strings.Contains(diagnostic, "not found"))
	}
	if unavailable {
		if prepared == "" {
			return core.WorkerRootLayout{}, &launchfence.WorkerInstallRequired{Root: root}
		}
		command = launchfence.Command(locator, prepared, "finish-cutover", "--root", root).WithPurpose("finish worker cutover")
		output, err = executor.Execute(&command)
		if err != nil {
			return core.WorkerRootLayout{}, err
		}
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return core.WorkerRootLayout{}, err
	}
	if worker.LaunchResult(strings.TrimSpace(string(output.Stdout))) != worker.LaunchPublished {
		return core.WorkerRootLayout{}, fmt.Errorf("finish worker cutover: %s", strings.TrimSpace(string(output.Stdout)))
	}
	return layout, nil
}

// ReadWorkerRootFence selects the layout from the installed launch record.
func ReadWorkerRootFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (worker.LaunchRecord, bool, error) {
	return ReadWorkerRootFenceWithPrepared(executor, locator, root, "")
}

// ReadWorkerRootFenceWithPrepared can finish cutover using an operation's staged worker.
func ReadWorkerRootFenceWithPrepared(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, prepared string) (worker.LaunchRecord, bool, error) {
	layout, err := SettledWorkerRootLayout(executor, locator, root, prepared)
	if err != nil {
		return worker.LaunchRecord{}, false, err
	}
	record, fenced, err := launchfence.ReadWorkerRootWithLayout(executor, locator, root, layout)
	var needsInstall *launchfence.WorkerInstallRequired
	if errors.As(err, &needsInstall) && prepared != "" {
		record, err = ReadLaunchFence(executor, locator, root, prepared)
	}
	return record, fenced, err
}

// WorkerEvidence describes the records written by the root's worker.
type WorkerEvidence struct {
	StartupFile, ExitFile             string
	WindowsProbeMode, WindowsExitMode string
	RequireLaunchID                   bool
}

// WorkerEvidenceLayout maps the root fence predicate to its evidence contract.
func WorkerEvidenceLayout(fenced bool) WorkerEvidence {
	layout := core.WorkerRootLayouts(fenced)
	if fenced {
		return WorkerEvidence{layout.StartupEvidence, layout.ExitEvidence, "fenced-probe", "fenced-exit", layout.RequireLaunchID}
	}
	return WorkerEvidence{layout.StartupEvidence, layout.ExitEvidence, "probe", "exit", layout.RequireLaunchID}
}

// FenceDeadWorker prevents an observed-dead launch from starting after its
// durable intent is settled. Occupied or changed state must be observed again.
func FenceDeadWorker(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) error {
	return FenceDeadWorkerWithPrepared(ctx, owner, executor, locator, root, "")
}

// FenceDeadWorkerUsingCandidate uses a staged worker when the installed one cannot read the fence.
func FenceDeadWorkerUsingCandidate(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, candidate *PreparedWorkerBinary) error {
	err := FenceDeadWorker(ctx, owner, executor, locator, root)
	var required *launchfence.WorkerInstallRequired
	if !errors.As(err, &required) || candidate == nil {
		return err
	}
	executable, err := candidate.Executable()
	if err != nil {
		return err
	}
	return FenceDeadWorkerWithPrepared(ctx, owner, executor, locator, root, executable)
}

// FenceDeadWorkerWithPrepared uses a recovery candidate when the installed worker cannot read the fence.
func FenceDeadWorkerWithPrepared(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, prepared string) error {
	layout, err := SettledWorkerRootLayout(executor, locator, root, prepared)
	if err != nil {
		// Settling without knowing the fence could let a pending launch start
		// after its session was settled.
		return fmt.Errorf("read the worker launch fence before settling a dead worker: %w", err)
	}
	if !layout.RequireLaunchID {
		return nil
	}
	installed, capable, err := ReadInstalledLaunchFence(executor, locator, root)
	if err != nil {
		return err
	}
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	if !capable {
		if prepared == "" {
			return &launchfence.WorkerInstallRequired{Root: root}
		}
		executable = prepared
		installed, err = ReadLaunchFence(executor, locator, root, executable)
		if err != nil {
			return err
		}
	}
	result, err := RevokeLaunchFence(ctx, owner, executor, locator, root, executable, installed)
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

// ReadResetLaunchFence settles cutover before reading with the installed worker.
func ReadResetLaunchFence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (worker.LaunchRecord, error) {
	if _, err := SettledWorkerRootLayout(executor, locator, root, ""); err != nil {
		return worker.LaunchRecord{}, err
	}
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	return ReadLaunchFence(executor, locator, root, executable)
}

// ResetWorkerRoot runs the reset as one operation under the target's root lock.
func ResetWorkerRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, mode, profile string, previous worker.LaunchRecord) (worker.LaunchResult, error) {
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	args := []string{"reset-root", "--root", root, "--mode", mode,
		"--expected-revision", strconv.FormatUint(previous.Revision, 10), "--expected-state", string(previous.State)}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	output, err := targets.ExecuteChecked(executor, launchfence.Command(locator, executable, args...))
	if err != nil {
		return "", err
	}
	result := worker.LaunchResult(strings.TrimSpace(string(output.Stdout)))
	switch result {
	case worker.LaunchDidRevoke, worker.LaunchOccupied, worker.LaunchUnexpectedRevision:
		return result, nil
	default:
		return "", fmt.Errorf("unknown worker reset result %q", result)
	}
}

// PublishLaunchFence asks the target to compare and publish under its root lock.
func PublishLaunchFence(ctx context.Context, owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, executable string, previous worker.LaunchRecord, operationID, buildID string, settings []byte) (worker.LaunchResult, error) {
	// The target stores only the current ID. Its revision rejects delayed
	// requests; the session owner must also refuse a fresh request for an
	// intent that has already been retired or replaced.
	if err := VerifyLaunchPlacement(ctx, owner, locator, root); err != nil {
		return "", err
	}
	if err := store.RecordWorkerRestartBuild(ctx, owner.SessionID(), operationID, buildID); err != nil {
		return "", err
	}
	if err := owner.MarkBootPublished(operationID); err != nil {
		return "", err
	}
	digest := sha256.Sum256(settings)
	args := []string{"publish-launch", "--root", root,
		"--expected-revision", strconv.FormatUint(previous.Revision, 10), "--expected-state", string(previous.State),
		"--operation-id", operationID, "--build-id", buildID, "--settings-digest", hex.EncodeToString(digest[:])}
	command := launchfence.Command(locator, executable, args...).WithSensitiveStdin(settings)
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

// VerifyLaunchPlacement checks that the permit still covers the selected worker root.
func VerifyLaunchPlacement(ctx context.Context, owner *store.WorkerPermit, locator *core.TargetsTargetLocator, root string) error {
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

// IdentifiesLaunch reports whether the records can be attributed to this launch.
func (p *WorkerProbe) IdentifiesLaunch() bool {
	if p.Holder != "" {
		return p.Startup != nil && p.Startup.LaunchID != "" || p.Exit != nil && p.Exit.LaunchID != ""
	}
	return p.Startup != nil || p.Exit != nil
}
