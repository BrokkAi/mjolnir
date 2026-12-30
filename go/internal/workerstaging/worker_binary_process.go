// Port of mj-worker-staging/src/worker_binary/process.rs.

package workerstaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// StopWorker stops the detached worker daemon at workerRoot without
// deleting its files.
//
// The script signals the worker's process group so a wedged ACP child dies
// with it. Checkpoint then restarts the daemon against the same relay root.
func StopWorker(owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	return runOwnedWorkerStop(owner, executor, locator, workerRoot, StopWorkerCommand)
}

// KillRetiredWorker kills a retired worker daemon at workerRoot at once,
// without the TERM grace StopWorker allows. Only for retirement, where the
// root is removed next and nothing in it needs an orderly shutdown.
func KillRetiredWorker(owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	return runOwnedWorkerStop(owner, executor, locator, workerRoot, func(locator *core.TargetsTargetLocator, root string) targets.ControlCommand {
		return targets.KillWorkerDaemonScript(root).IntoLocatorCommand(
			core.SshTrafficClassControl, locator, "kill retired Mjolnir worker daemon")
	})
}

func runOwnedWorkerStop(owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, command func(locator *core.TargetsTargetLocator, root string) targets.ControlCommand) error {
	root, err := core.WorkerRoot(locator, owner.SessionID())
	if err != nil {
		return err
	}
	if root != workerRoot {
		return errors.New("worker owner does not cover the selected root")
	}

	spec := command(locator, workerRoot).UnstagedCommand()
	var output core.CommandOutput
	if WindowsHost(locator) != nil {
		output, err = executor.Execute(&spec)
	} else {
		output, err = targets.RunControl(executor, ControlWorker{}, locator, owner.SessionID(), command(locator, workerRoot))
	}
	if err != nil || output.Status != 0 {
		if WindowsHost(locator) != nil {
			if err != nil {
				return fmt.Errorf("worker stop unknown: %w", err)
			}
			if output.Status == 255 {
				return fmt.Errorf("worker stop unknown (status %d): %s", output.Status, output.Stderr)
			}
			missing, fallbackErr := windowsMissingControl(executor, locator, workerRoot)
			if fallbackErr == nil && missing {
				return nil
			}
			return fmt.Errorf("worker stop unknown (status %d): %w", output.Status, fallbackErr)
		}
		if err != nil {
			return err
		}

	}
	_, err = core.CheckedCommandOutput(&spec, output)
	return err
}

// RunControlCommand runs a control command (a script from
// targets.WorkerDaemon*Script or targets.StopWorkerDaemonScript), staging
// the control worker only when the root cannot serve it.
//
// The script picks, on the target and against the file it is about to run,
// the root's own `hel` or a staged `hel-control*` that proves it has the
// subcommand, and exits 78 when none does. The daemon keeps no record of
// that decision. On 78 this stages the control worker (a hard link to the
// current build's worker-store entry under the stable name
// targets.ControlWorkerPath; the worker never executes it, so this is not a
// worker swap and needs no swap admission) and reruns the command once. A
// second 78 is an error: the staged build does not serve the subcommand. A
// binary that passed the probe and then exits 2 lost a race with an install
// between probe and exec; that surfaces as the command's ordinary failure
// and the caller retries it as it would any failed control command.
//
// Deadlines: the command runs on the caller's executor, deadline included.
// The staging, meaning publication of the build to the store plus the link
// (and any wait behind another publication of the same digest), runs
// without the caller's deadline and keeps its cancellation, because it is
// the work a stop's timeout does not name. The untimed scope pauses that
// deadline so the rerun retains its budget.
func RunControlCommand(caller core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, command *core.CommandSpec) (core.CommandOutput, error) {
	return targets.RunStagedControlCommand(caller, ControlWorker{}, locator, sessionID, command)
}

// ControlWorker stages the current build's worker as a root's control
// worker. Every targets.WorkerControlPlan is executed with this.
type ControlWorker struct{}

func (ControlWorker) ResolveWindowsControlFailure(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, subcommand string, original core.CommandOutput, controlErr error) (core.CommandOutput, error) {
	missing, err := windowsMissingControl(executor, locator, root)
	if err != nil || !missing {
		return original, fmt.Errorf("Windows %s control unknown: %v (status %d); fallback: %v", subcommand, controlErr, original.Status, err)
	}
	if subcommand == "liveness" {
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	}
	return core.CommandOutput{}, nil
}

func (ControlWorker) RunWindowsStoreOperation(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string) (core.CommandOutput, error) {
	output, err := RunWindowsWorkerOperationForRecovery(executor, locator, args)
	if errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return output, fmt.Errorf("%w: %w", targets.ErrWindowsHelperUnavailable, err)
	}
	return output, err
}

// CheckLocalWindowsOwner applies the same missing-control rule as SSH.
func (ControlWorker) CheckLocalWindowsOwner(root string) error {
	held, err := worker.WorkerRootOwnerIsHeld(root)
	if err != nil {
		return fmt.Errorf("Windows worker ownership is unknown; destroy the session: %w", err)
	}
	if held {
		return errors.New("Windows worker ownership is unknown; destroy the session")
	}
	return nil
}

// StopLocalWindowsOwner kills the identified job before local destruction,
// as `worker stop --kill` does.
func (ControlWorker) StopLocalWindowsOwner(root string) error {
	return worker.WorkerStopStop(root, 0)
}

func (ControlWorker) StageControlWorker(caller core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, root string) error {
	return stageControlWorker(caller, locator, sessionID, root)
}

func stageControlWorker(caller core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, root string) error {
	untimed := core.NewWithoutDeadline(caller)
	defer untimed.End()
	worker, err := WorkerInstallForTarget(locator, untimed)
	if err != nil {
		return fmt.Errorf("the current worker cannot be installed for %s, so its worker cannot be stopped or probed: %w", root, err)
	}
	if err := InstallWorkerBinary(untimed, locator, sessionID, worker, targets.ControlWorkerName); err != nil {
		return fmt.Errorf("install the current worker for %s: %w", root, err)
	}
	return nil
}

// ProbeInstalledWorkerLiveness never installs a control worker. On POSIX
// status 78 leaves liveness unknown until the lifecycle owner can stage one.
func ProbeInstalledWorkerLiveness(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) (core.CommandOutput, error) {
	if _, windows := targets.WindowsTargetOf(locator); windows {
		// Windows already uses only installed controls and checks ownership
		// before reporting a missing executable as a dead worker.
		return ProbeWorkerLiveness(executor, locator, sessionID, workerRoot)
	}
	command := WorkerLivenessCommand(locator, workerRoot).UnstagedCommand()
	return executor.Execute(&command)
}

var ErrWindowsWorkerLivenessUnknown = l10n.NewError("Windows worker liveness is unknown. If the worker executable is missing, restart the daemon or destroy the session.")

// ProbeWorkerLiveness asks the installed control on Windows. POSIX may stage
// a control worker if the root cannot serve the command.
func ProbeWorkerLiveness(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) (core.CommandOutput, error) {

	return probeWorkerLiveness(executor, locator, sessionID, workerRoot, false)
}

// ProbeWorkerLivenessForRecovery requests preparation only for its fallback.
func ProbeWorkerLivenessForRecovery(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) (core.CommandOutput, error) {
	return probeWorkerLiveness(executor, locator, sessionID, workerRoot, true)
}

func probeWorkerLiveness(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string, recovery bool) (core.CommandOutput, error) {
	command := WorkerLivenessCommand(locator, workerRoot).UnstagedCommand()
	if WindowsHost(locator) != nil {
		output, err := executor.Execute(&command)
		if err != nil || output.Status != 0 {
			var missing bool
			var fallbackErr error
			if recovery && err == nil && output.Status != 255 {
				missing, fallbackErr = windowsMissingControlForRecovery(executor, locator, workerRoot)
			} else {
				missing, fallbackErr = windowsMissingControl(executor, locator, workerRoot)
			}
			if fallbackErr == nil && missing {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
			return output, fmt.Errorf("%w control error %v (status %d); fallback: %w", ErrWindowsWorkerLivenessUnknown, err, output.Status, fallbackErr)
		}
		switch strings.TrimSpace(lossyText(output.Stdout)) {
		case "alive", "starting", "dead":
			return output, nil
		default:
			return output, fmt.Errorf("invalid worker liveness %q", output.Stdout)
		}
	}
	output, err := targets.RunControl(executor, ControlWorker{}, locator, sessionID, WorkerLivenessCommand(locator, workerRoot))
	if localWindows(locator) {
		if err != nil {
			return output, fmt.Errorf("worker liveness unknown; destroy the session: %w", err)
		}
		if output.Status != 0 {
			return output, fmt.Errorf("worker liveness unknown; destroy the session (status %d): %s", output.Status, output.Stderr)
		}
	}
	return output, err
}

// InspectWorkerReceipts reads command receipts with the root's own current
// worker or the daemon's staged control worker while the caller holds
// lifecycle ownership for the root.
func InspectWorkerReceipts(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string, commandIDs []string) (map[string]bool, error) {
	output, err := inspectWorkerRoot(executor, locator, sessionID, workerRoot, "receipt-check", commandIDs)
	if err != nil {
		return nil, err
	}
	var result struct {
		HandledCommands map[string]bool `json:"handled_commands"`
	}
	if err := core.SerdeDecodeStruct(output, &result, false); err != nil {
		return nil, fmt.Errorf("parse relay receipt inspection: %w", err)
	}
	for _, id := range commandIDs {
		if _, ok := result.HandledCommands[id]; !ok {
			return nil, fmt.Errorf("inspection omitted receipt %s", id)
		}
	}
	return result.HandledCommands, nil
}

// StoppedWorker is what a stopped worker left in its root.
type StoppedWorker struct {
	core.RelayOperationalState
	NativeUseEvidence *core.NativeSessionUseEvidence
	// UnfinishedToolRequests counts the tool requests with an effect that the
	// daemon has not finished. The journal does not show them.
	UnfinishedToolRequests int
}

// InspectStoppedWorker is the state that a stopped worker's root holds, nil
// for a root without one, with its times on this host's clock
// (core.RelayOperationalState.OnThisClock). The caller holds lifecycle
// ownership for the root.
func InspectStoppedWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) (*StoppedWorker, error) {
	sentMs := core.EpochMillis()
	output, err := inspectWorkerRoot(executor, locator, sessionID, workerRoot, "summary", nil)
	if err != nil {
		return nil, err
	}
	receivedMs := core.EpochMillis()
	var result struct {
		NativeUseEvidence *core.NativeSessionUseEvidence `json:"native_use_evidence"`
		Operational       *core.RelayOperationalState    `json:"operational"`
		// Only this daemon's own build answers, so it always sends its time.
		WorkerTimeMs           int64 `json:"worker_time_ms"`
		UnfinishedToolRequests int   `json:"unfinished_tool_requests"`
	}
	if err := core.SerdeDecodeStruct(output, &result, false); err != nil {
		return nil, fmt.Errorf("parse stopped worker inspection: %w", err)
	}
	if result.Operational == nil {
		return nil, nil
	}
	operational := result.Operational.OnThisClock(core.NewWorkerClock(sentMs, result.WorkerTimeMs, receivedMs))
	// No harness of it can be waited for.
	operational.CheckpointOnly = true
	return &StoppedWorker{
		RelayOperationalState:  operational,
		NativeUseEvidence:      result.NativeUseEvidence,
		UnfinishedToolRequests: result.UnfinishedToolRequests,
	}, nil
}

// InspectStoppedWorkerEvents reads the retained journal while the caller holds
// lifecycle ownership for the stopped worker.
func InspectStoppedWorkerEvents(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) ([]core.RelayEvent, error) {
	output, err := inspectWorkerRoot(executor, locator, sessionID, workerRoot, "export-events", nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Events []core.RelayEvent `json:"events"`
	}
	if err := core.SerdeDecodeStruct(output, &result, false); err != nil {
		return nil, fmt.Errorf("parse stopped worker events: %w", err)
	}
	return result.Events, nil
}

func inspectWorkerRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot, mode string, commandIDs []string) ([]byte, error) {
	args := []string{"inspect-root", "--root", workerRoot, "--mode", mode}
	for _, id := range commandIDs {
		args = append(args, "--command-id", id)
	}
	if host, windows := targets.WindowsTargetOf(locator); windows {
		if host.Local() {
			output, err := worker.InspectRoot(workerRoot, mode, commandIDs)
			if store.IsLocalFailure(err) {
				// The journal is the worker's database, not this daemon's store.
				err = errors.New(err.Error())
			}
			return output, err
		}
		output, err := ControlWorker{}.RunWindowsStoreOperation(executor, locator, args)
		if err == nil && output.Status != 0 {
			err = fmt.Errorf("inspect the stopped worker (status %d): %s", output.Status, output.Stderr)
		}
		return output.Stdout, err
	}
	sessionWorker := core.PosixQuote(core.Text(core.Join(workerRoot, "hel")))
	controlWorker := core.PosixQuote(targets.ControlWorkerPath(workerRoot))
	build := core.PosixQuote(core.WorkerBuildID())
	script := fmt.Sprintf("if [ -x %s ] && [ \"$(%s worker build-id 2>/dev/null)\" = %s ]; then "+
		"worker=%s; "+
		"elif [ -x %s ] && [ \"$(%s worker build-id 2>/dev/null)\" = %s ]; then "+
		"worker=%s; "+
		"else exit 78; fi\nexec \"$worker\" %s",
		sessionWorker, sessionWorker, build, sessionWorker,
		controlWorker, controlWorker, build, controlWorker,
		core.JoinRemoteCommand(append([]string{"worker"}, args...)))
	command := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).
		WithPurpose("inspect stopped worker")
	output, err := RunControlCommand(executor, locator, sessionID, &command)
	if err != nil {
		return nil, err
	}
	output, err = core.CheckedCommandOutput(&command, output)
	return output.Stdout, err
}

// StopWorkerAfterTargetRecovery restores a stopped Podman target before
// signaling its worker. Checkpoint recovery uses this instead of assuming
// every persisted target is running. ctx carries the session's worker
// permit (Rust: worker_lifecycle's task-local).
func StopWorkerAfterTargetRecovery(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) error {
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return err
	}
	target, err := targets.TargetRecoveryPlan(locator, sessionID)
	if err != nil {
		return err
	}
	if _, err := targets.EnsureRecoveryTargetRunning(executor, target); err != nil {
		return fmt.Errorf("restore Mjolnir worker target: %w", err)
	}
	return StopWorker(owner, executor, locator, workerRoot)
}

func StopWorkerCommand(locator *core.TargetsTargetLocator, workerRoot string) targets.ControlCommand {
	return targets.StopWorkerDaemonScript(workerRoot).IntoLocatorCommand(
		core.SshTrafficClassControl, locator, "stop Mjolnir worker daemon")
}

func WorkerLivenessCommand(locator *core.TargetsTargetLocator, workerRoot string) targets.ControlCommand {
	return targets.WorkerDaemonLivenessScript(workerRoot).IntoLocatorCommand(
		core.SshTrafficClassControl, locator, "probe Mjolnir worker daemon liveness")
}

// WorkerRecovery is whether a session's worker root holds anything a worker
// could recover.
type WorkerRecovery int

const (
	// WorkerRecoveryRecoverable: the root has relay state or a relay
	// journal.
	WorkerRecoveryRecoverable WorkerRecovery = iota
	// WorkerRecoveryNothingToRecover: the root is absent, or exists without
	// relay state or a journal: no worker ever got as far as its durable
	// relay there. A checkpoint-only worker refuses such a root
	// ("checkpoint recovery requires existing relay state"), so there is
	// nothing to synchronize.
	WorkerRecoveryNothingToRecover
	// WorkerRecoveryUnknown: the probe itself failed (SSH, Podman, a stopped
	// container, a lookup error), so the root may hold state. Callers must
	// treat this as recoverable.
	WorkerRecoveryUnknown
)

// String is the Rust variant name (Debug).
func (r WorkerRecovery) String() string {
	switch r {
	case WorkerRecoveryRecoverable:
		return "Recoverable"
	case WorkerRecoveryNothingToRecover:
		return "NothingToRecover"
	default:
		return "Unknown"
	}
}

// WorkerRecoveryCommand reports `recoverable`, `nothing` (present without
// relay state), or `absent`. Lookup failures exit nonzero; Resume needs
// absence, not just no relay state.
func WorkerRecoveryCommand(locator *core.TargetsTargetLocator, workerRoot string) core.CommandSpec {
	return directoryProbeCommand(locator, workerRoot, true).WithPurpose("probe Mjolnir worker root")
}

// DirectoryAvailable checks for a directory on the target.
// Only a confirmed absence returns false without an error.
func DirectoryAvailable(backend *core.TargetsTargetLocator, directory string, executor core.CommandExecutor) (bool, error) {
	if _, windows := targets.WindowsTargetOf(backend); windows {
		return targets.OperationsFor(backend, ControlWorker{}).WindowsDirectoryExists(executor, directory)
	}
	command := DirectoryPresenceCommand(backend, directory)
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		return false, fmt.Errorf("cannot inspect retained directory %s: %s", core.RustDebugString(directory), core.LossyUTF8(output.Stderr))
	}
	switch value := strings.TrimSpace(core.LossyUTF8(output.Stdout)); value {
	case "present":
		return true, nil
	case "absent":
		return false, nil
	case "not-directory":
		return false, fmt.Errorf("%w: %s", core.ErrPathNotDirectory, core.RustDebugString(directory))
	default:
		return false, fmt.Errorf("unexpected directory presence response %s", core.RustDebugString(value))
	}
}

// DirectoryPresenceCommand: positive directory presence/absence; lookup
// failures, and a directory that cannot be read, remain errors.
func DirectoryPresenceCommand(locator *core.TargetsTargetLocator, directory string) core.CommandSpec {
	return directoryProbeCommand(locator, directory, false).WithPurpose("probe retained environment directory")
}

// entriesNamed is a shell command that prints, as `./name`, the entries of a
// directory that have one of the names. It fails when the directory cannot be
// read. The target's settings can change the names that ls prints and what a
// shell pattern expands to, but not what find finds (#2613). directory is shell
// text. `cd -P` follows a link before a `..` after it, as `[ -d ]` does.
func entriesNamed(directory string, names ...string) string {
	tests := make([]string, len(names))
	for i, name := range names {
		tests[i] = "-name " + core.PosixQuote(core.FindLiteral.Replace(name))
	}
	return "CDPATH= cd -P -- " + directory + " && LC_ALL=C find . -mindepth 1 -maxdepth 1 \\( " + strings.Join(tests, " -o ") + " \\) -print"
}

// provePathAbsent: a failed file test is not absence. Climb to a readable
// ancestor directory: if it holds the next component, the failed lookup is
// Unknown. Only a readable directory without that component proves absence.
func provePathAbsent(path, answer string, requireDirectory bool) string {
	var missing strings.Builder
	for _, ancestor := range pathAncestors(path) {
		name, ok := pathFileName(ancestor)
		if !ok {
			continue
		}
		if requireDirectory {
			// POSIX test cannot distinguish a dangling link from EACCES or EIO
			// looking up its target. Both return ErrPathNotDirectory to keep placement.
			fmt.Fprintf(&missing, `p=%s; if [ ! -d "$p" ] && { [ -e "$p" ] || [ -L "$p" ]; }; then printf 'not-directory\n'; exit 0; fi; `, core.PosixQuote(strings.TrimRight(ancestor, "/")))
		}
		parent, ok := pathParent(ancestor)
		if !ok || parent == "" {
			parent = "."
		}
		fmt.Fprintf(&missing, "if [ -d %s ] && found=$(%s); then [ -z \"$found\" ] || exit 1; printf '%%s\\n' %s; exit 0; fi; ",
			core.PosixQuote(parent), entriesNamed(core.PosixQuote(parent), name), core.PosixQuote(answer))
	}
	return missing.String()
}

func directoryProbeCommand(locator *core.TargetsTargetLocator, directory string, relayContents bool) core.CommandSpec {
	missing := provePathAbsent(directory, "absent", !relayContents)
	present := "ls -- \"$root\" >/dev/null || exit 1; printf 'present\\n';"
	if relayContents {
		receipts := []string{"resume-checkout-recovery.json", "resume-parent-recovery.json"}
		present = "nl='\n'; found=$(" + entriesNamed(`"$root"`, append(receipts, core.RelayRootDurableArtifacts...)...) + ") || exit 1; " +
			"case \"$nl$found$nl\" in *\"$nl./resume-checkout-recovery.json$nl\"*) printf 'checkout-partial\\n';; " +
			"*\"$nl./resume-parent-recovery.json$nl\"*) printf 'partial\\n';; " +
			"\"$nl$nl\") printf 'nothing\\n';; *) printf 'recoverable\\n';; esac;"
	}
	script := "root=" + core.PosixQuote(directory) + "; " +
		"if [ -d \"$root\" ]; then " +
		present + " " +
		"else " + missing + " exit 1; fi"
	return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script})
}

// WorkerRecoveryOf is Rust's `worker_recovery` (renamed: Go cannot have a
// function and a type both named WorkerRecovery).
//
// It asks the target whether workerRoot holds anything to recover. Only the
// install step creates a child's root and only its cleanup removes it, and
// only a worker that reached its durable relay writes relay state there.
//
// A worker that is still starting has not written relay state yet, so an
// empty root counts as nothing to recover only when no worker for it is
// running afterwards. Liveness is checked after the listing, so a worker
// that started in between is seen.
func WorkerRecoveryOf(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) WorkerRecovery {
	answer := func(command core.CommandSpec) (string, bool) {
		output, err := executor.Execute(&command)
		if err != nil || output.Status != 0 {
			return "", false
		}
		return strings.TrimSpace(lossyText(output.Stdout)), true
	}
	recovery, ok := answer(WorkerRecoveryCommand(locator, workerRoot))
	if !ok {
		return WorkerRecoveryUnknown
	}
	switch recovery {
	case "recoverable", "partial", "checkout-partial":
		return WorkerRecoveryRecoverable
	case "nothing", "absent":
	default:
		return WorkerRecoveryUnknown
	}
	// Unknown keeps the conservative outcome; the log says why.
	liveness, err := func() (string, error) {
		output, err := ProbeWorkerLiveness(executor, locator, sessionID, workerRoot)
		if err != nil {
			return "", err
		}
		if output.Status != 0 {
			return "", fmt.Errorf("worker liveness probe exited with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
		}
		return strings.TrimSpace(lossyText(output.Stdout)), nil
	}()
	switch {
	case err != nil:
		slog.Warn("could not probe worker liveness; recovery stays undetermined",
			"session_id", sessionID, "worker_root", workerRoot, "error", err.Error())
		return WorkerRecoveryUnknown
	case liveness == "dead":
		return WorkerRecoveryNothingToRecover
	case liveness == "alive" || liveness == "starting":
		return WorkerRecoveryRecoverable
	default:
		slog.Warn("worker liveness probe gave an unrecognised answer; recovery stays undetermined",
			"session_id", sessionID, "worker_root", workerRoot, "answer", liveness)
		return WorkerRecoveryUnknown
	}
}

// WorkerExitRecordReadOf reads the worker's exit record, or JSON null when
// it left none. Reads only, so it works on a target whose disk is full.
func WorkerExitRecordReadOf(locator *core.TargetsTargetLocator, workerRoot string, layout core.WorkerRootLayout) targets.WorkerExitRecordRead {
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		if windows.Local() {
			return targets.WorkerExitRecordRead{LocalRoot: workerRoot, Name: layout.ExitEvidence}
		}
		return targets.WorkerExitRecordRead{}
	}
	command := workerExitRecordCommand(locator, workerRoot, layout.ExitEvidence)
	return targets.WorkerExitRecordRead{Command: &command}
}

// workerExitRecordCommand prints the exit record of a POSIX root.
func workerExitRecordCommand(locator *core.TargetsTargetLocator, workerRoot, name string) core.CommandSpec {

	path := workerRoot + "/" + name
	missing := provePathAbsent(path, "null", false)
	script := "path=" + core.PosixQuote(path) + "; " +
		"if [ -e \"$path\" ]; then exec cat -- \"$path\"; fi; " +
		missing + " exit 1"
	return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).
		WithPurpose("read the Mjolnir worker's exit record")
}

// WorkerRecoveryRecordsCommand reads a POSIX worker root's ownership marker for
// recovery, or prints `absent` when the root provably has no marker. After the
// marker comes what the root holds of the peer metadata, which records a bare
// SSH worker's workspace: the JSON string "present", the bytes of peer.json
// and "ok", or "unreadable" when cat failed; "absent" when the root provably
// has no peer.json; or "unreadable" when that cannot be proven. A problem with
// peer.json never costs the marker. Any other outcome exits non-zero, and a
// command that never ran prints neither answer (#3052, #3117).
// core.WorkerRecoveryRecords gives the same records on Windows.
func WorkerRecoveryRecordsCommand(locator *core.TargetsTargetLocator, workerRoot string) core.CommandSpec {
	marker := workerRoot + "/ownership.json"
	peer := workerRoot + "/" + core.WorkerPeerFile
	script := "marker=" + core.PosixQuote(marker) + "; peer=" + core.PosixQuote(peer) + "; " +
		"if [ -e \"$marker\" ]; then printf 'present\\n'; cat -- \"$marker\" || exit 1; printf '\\n'; " +
		"if [ -e \"$peer\" ]; then printf '\"present\"\\n'; " +
		"if cat -- \"$peer\"; then printf '\\n\"ok\"\\n'; else printf '\\n\"unreadable\"\\n'; fi; exit 0; fi; " +
		"( " + provePathAbsent(peer, `"absent"`, false) + " exit 1 ) || printf '\"unreadable\"\\n'; exit 0; fi; " +
		provePathAbsent(marker, "absent", false) + " exit 1"
	return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).
		WithPurpose("read worker ownership marker")
}

// RecordedExitReason is the reason a worker recorded for its exit, and when
// (epoch seconds, nil when unknown), from what WorkerExitRecordReadOf read.
// False when there is no readable record: a reserved record that says `null`
// means the worker left no reason.
func RecordedExitReason(output []byte) (reason string, at *uint64, ok bool) {
	record, err := ReadWorkerExitRecord(output)
	if err != nil || record == nil {
		return "", nil, false
	}
	if timestamp, ok := record.Timestamp(); ok {
		at = &timestamp
	}
	return record.Reason, at, true
}

// ReadWorkerExitRecord decodes an exit record; nil for a JSON null. It is
// the one decoding every reader of an exit record uses, fenced or not,
// local or remote: the launch fence reserves the exit file holding `null`
// padded with spaces (worker.Reserve), so a padded null means the worker
// left no exit record, exactly like a missing one.
func ReadWorkerExitRecord(output []byte) (*WorkerExitRecord, error) {
	if bytes.Equal(bytes.TrimSpace(output), []byte("null")) {
		return nil, nil
	}
	var record *WorkerExitRecord
	if err := json.Unmarshal(output, &record); err != nil {
		return nil, fmt.Errorf("decode the worker's exit record: %w", err)
	}
	return record, nil
}

// AdmitWorkerStart verifies placement and installs credentials before dispatch.
func AdmitWorkerStart(owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, github *core.GithubConfig) error {
	root, err := core.WorkerRoot(locator, owner.SessionID())
	if err != nil {
		return err
	}
	if root != workerRoot {
		return errors.New("worker owner does not cover the selected root")
	}
	session, err := store.ReadDurableSessionRecord(owner.SessionID())
	if err != nil {
		return err
	}
	if session == nil {
		return errors.New("session disappeared before worker launch admission")
	}
	target := session.Target
	if target == nil {
		return errors.New("worker has no durable placement")
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	backend, err := targets.BackendLocator(target, session, &config)
	if err != nil {
		return err
	}
	if !backend.Equal(*locator) {
		return errors.New("worker launch does not match its admitted placement")
	}
	if err := store.AdmitEnvironmentWorker(owner.SessionID(), target); err != nil {
		return err
	}
	if github.SessionTokenPath != nil {
		session, err := store.ReadDurableSessionRecord(owner.SessionID())
		if err != nil {
			return err
		}
		if session == nil {
			return errors.New("session disappeared before installing its GitHub token")
		}
		// A credential-free session never holds a token.
		if !session.NoGithubCredentials {
			if err := InstallConfiguredSessionGithubToken(github, executor, locator, workerRoot); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrWorkerLaunchOccupied means a worker holds the launch root.
var ErrWorkerLaunchOccupied = errors.New("worker launch root is occupied")

// Decode only the projection used by credential sync. The target validates
// the complete settings on publication.
func launchCredentialSettings(settings []byte) (core.WorkerLaunchConfig, error) {
	var launch struct {
		AcceptedReloadOperationID *string           `json:"accepted_reload_operation_id"`
		Harness                   core.HarnessKind  `json:"harness"`
		Home                      string            `json:"harness_home"`
		Environment               map[string]string `json:"environment"`
		TargetEnvironment         map[string]string `json:"target_environment"`
	}
	if err := json.Unmarshal(settings, &launch); err != nil {
		return core.WorkerLaunchConfig{}, fmt.Errorf("decode worker launch settings for credential selection: %w", err)
	}
	return core.WorkerLaunchConfig{Harness: launch.Harness, HarnessHome: launch.Home, Environment: launch.Environment, TargetEnvironment: launch.TargetEnvironment, AcceptedReloadOperationID: launch.AcceptedReloadOperationID}, nil
}

// SettleDeadWorkerForRepair retires an abandoned boot before replacement.
// Only Move recovery can interpret the fenced journal of a parked Move.
func SettleDeadWorkerForRepair(ctx context.Context, owner *store.WorkerPermit, target core.TargetLocator, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	id := owner.SessionID()
	if err := store.RequireNoStartingParkedMove(id); err != nil {
		return err
	}
	output, err := ProbeWorkerLiveness(executor, locator, id, workerRoot)
	if err != nil {
		return err
	}
	if output.Status != 0 || strings.TrimSpace(lossyText(output.Stdout)) != "dead" {
		return errors.New("worker replacement is still booting; reconnect before restarting it")
	}
	if err := FenceDeadWorker(ctx, owner, executor, locator, workerRoot); err != nil {
		return err
	}
	return owner.SettleDeadRestart(ctx, target)
}

// StartWorkerDurably: every accepted boot is protected by the durable
// replacement state machine. This includes provisioning and resume, not
// just automatic upgrades. ctx is the context the owner's restart records
// are written under (Rust: worker_lifecycle's task-local).
func StartWorkerDurably(ctx context.Context, owner *store.WorkerPermit, target core.TargetLocator, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, github *core.GithubConfig, settings []byte) error {
	return StartWorkerDurablyWithAwsProfile(ctx, owner, target, executor, locator, workerRoot, github, nil, settings)
}

// StartWorkerDurablyWithAwsProfile is StartWorkerDurably that first binds
// the staged AWS profile to the boot, when stagedAwsProfile is non-nil (it
// may point at nil, which clears the pin).
func StartWorkerDurablyWithAwsProfile(ctx context.Context, owner *store.WorkerPermit, target core.TargetLocator, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, github *core.GithubConfig, stagedAwsProfile **string, settings []byte) error {
	if err := owner.VerifyTarget(target); err != nil {
		return err
	}
	id := owner.SessionID()
	// launchEffect is the launch machine's decision on the stored intent's
	// phase (Rust's `worker_restart_machine::launch(worker_restart_phase(id)?,
	// same_operation, false)`).
	launchEffect := func(sameOperation bool) (core.WorkerRestartMachineEffect, error) {
		phase, err := store.WorkerRestartPhaseOf(id)
		if err != nil {
			return core.WorkerRestartMachineEffect{}, err
		}
		var machinePhase *core.WorkerRestartMachinePhase
		if phase != nil {
			value := core.WorkerRestartMachinePhase(*phase)
			machinePhase = &value
		}
		return core.WorkerRestartMachineLaunch(machinePhase, sameOperation, false), nil
	}
	intent, err := store.LoadWorkerRestart(id)
	if err != nil {
		return err
	}
	if intent != nil {
		effect, err := launchEffect(owner.OwnsBoot(intent.OperationID))
		if err != nil {
			return err
		}
		if effect == core.WorkerRestartMachineEffectProbeDeadAndSettle {
			if err := SettleDeadWorkerForRepair(ctx, owner, target, executor, locator, workerRoot); err != nil {
				return err
			}
		}
	}
	existing, err := store.LoadWorkerRestart(id)
	if err != nil {
		return err
	}
	// With no intent the machine sees no phase, so it asks for one.
	effect := core.WorkerRestartMachineLaunch(nil, true, false)
	if existing != nil {
		if effect, err = launchEffect(true); err != nil {
			return err
		}
	}
	if effect == core.WorkerRestartMachineEffectWriteIntent {
		if err := owner.BeginRestart(ctx, target, ""); err != nil {
			return err
		}
	}
	if intent, err = store.LoadWorkerRestart(id); err != nil {
		return err
	}
	if intent == nil {
		return errors.New("worker boot intent disappeared")
	}
	if intent.OperationID != owner.BootID() {
		return errors.New("another worker replacement is still pending")
	}
	if effect, err = launchEffect(true); err != nil {
		return err
	}
	if effect == core.WorkerRestartMachineEffectAdvancePhase(core.WorkerRestartMachinePhaseSwapping) {
		if err := store.AdvanceWorkerRestart(ctx, id, owner.BootID(), store.WorkerRestartPhase(core.WorkerRestartMachinePhaseSwapping)); err != nil {
			return err
		}
	}
	if effect, err = launchEffect(true); err != nil {
		return err
	}
	if effect != core.WorkerRestartMachineEffectStartWorker {
		return errors.New("worker replacement has already launched")
	}
	if settings == nil {
		return errors.New("worker launch settings are missing")
	}
	if err := VerifyLaunchPlacement(ctx, owner, locator, workerRoot); err != nil {
		return err
	}
	executable := launchfence.InstalledWorker(locator, workerRoot)
	build, err := InstalledWorkerBuildID(executor, locator, executable)
	if err != nil {
		return err
	}
	if build != core.WorkerBuildID() {
		return errors.New("installed worker build does not match the daemon")
	}
	record, err := ReadLaunchFence(executor, locator, workerRoot, executable)
	if err != nil {
		return err
	}
	previousReload := record.IncludedReloadID
	retry := record.OperationID == owner.BootID() && record.State == worker.LaunchPending
	if !retry {
		// A retry of an already pending boot uses the settings in its fence.
		// Only bind a new AWS selection when publishing new settings.
		launch, err := launchCredentialSettings(settings)
		if err != nil {
			return err
		}
		if err := store.RecordWorkerRestartAWS(ctx, id, owner.BootID(), stagedAwsProfile, launch.LaunchCredentials(locator.HostOS())); err != nil {
			return err
		}
		result, publishErr := PublishLaunchFence(ctx, owner, executor, locator, workerRoot, executable, record, owner.BootID(), core.WorkerBuildID(), settings)
		if publishErr != nil {
			// The target may have committed before the acknowledgement was lost.
			record, err = ReadLaunchFence(executor, locator, workerRoot, executable)
			if err != nil || record.OperationID != owner.BootID() || record.State != worker.LaunchPending || record.BuildID != core.WorkerBuildID() {
				return publishErr
			}
		} else if result == worker.LaunchOccupied {
			return ErrWorkerLaunchOccupied
		} else if result != worker.LaunchPublished {
			return fmt.Errorf("worker launch publication: %s", result)
		} else {
			record, err = ReadLaunchFence(executor, locator, workerRoot, executable)
			if err != nil {
				return err
			}
		}
	}
	if record.OperationID != owner.BootID() || record.State != worker.LaunchPending || record.BuildID != core.WorkerBuildID() || record.BootInputs == "" {
		return errors.New("published worker launch is no longer pending")
	}
	// A committed Move can supersede the proposed settings during
	// publication. A retry may have missed the publication acknowledgement.
	if record.IncludedReloadID != "" && (retry || record.IncludedReloadID != previousReload) {
		files, err := targets.OperationsFor(locator, ControlWorker{}).ReadSuspendRecords(executor, id, workerRoot, []string{core.CurrentWorkerSettingsName(true)}, "read committed Move settings")
		if err != nil {
			return err
		}
		if len(files) != 1 || files[0] == nil {
			return errors.New("published worker settings are missing")
		}
		launch, err := launchCredentialSettings(*files[0])
		if err != nil {
			return err
		}
		// Later boots inherit the fence's reload ID. Only the matching
		// committed settings supersede a retry's original AWS selection.
		if !retry || (launch.AcceptedReloadOperationID != nil && *launch.AcceptedReloadOperationID == record.IncludedReloadID) {
			winning := launch.WorkerAWS(locator.HostOS())
			if err := store.RecordWorkerRestartAWS(ctx, id, owner.BootID(), &winning.StagedAwsProfile, *winning.LaunchedAwsProvider); err != nil {
				return err
			}
		}
	}
	before := core.WorkerRestartMachineBeforeStartWorker()
	if before.Kind != core.WorkerRestartMachineEffectKindAdvancePhase {
		panic("worker launch returned an unrelated effect")
	}
	if err := store.AdvanceWorkerRestart(ctx, id, owner.BootID(), store.WorkerRestartPhase(before.Phase)); err != nil {
		return err
	}
	if err := AdmitWorkerStart(owner, executor, locator, workerRoot, github); err != nil {
		return err
	}
	pending := func(current worker.LaunchRecord) bool {
		return current.State == worker.LaunchPending && current.OperationID == record.OperationID && current.Revision == record.Revision
	}
	settle := func() (worker.LaunchRecord, error) {
		result, err := SettleLaunchFence(executor, locator, workerRoot, executable)
		if err != nil {
			return worker.LaunchRecord{}, err
		}
		if result == worker.LaunchOccupied {
			return worker.LaunchRecord{}, ErrWorkerLaunchOccupied
		}
		return ReadLaunchFence(executor, locator, workerRoot, executable)
	}
	current, err := settle()
	if err != nil {
		return err
	}
	if !pending(current) {
		return errors.New("published worker launch is no longer pending")
	}
	command := StartFencedWorkerCommand(locator, workerRoot, record.BootInputs, record.OperationID, record.Revision)
	_, err = targets.ExecuteChecked(executor, command)
	if err == nil {
		return nil
	}
	// The worker may accept the launch before either read. Only a still
	// pending launch can be retried after settlement.
	current, checkErr := ReadLaunchFence(executor, locator, workerRoot, executable)
	if checkErr == nil && pending(current) {
		current, checkErr = settle()
	}
	if checkErr != nil {
		// Only pre-dispatch occupancy proves we can release the restart intent.
		return &StartCommandError{Err: fmt.Errorf("%w (launch fence recheck: %v)", err, checkErr)}
	}
	if !pending(current) {
		// AcceptLaunch advances the revision. Later settings changes can
		// advance it again without changing the launch identity.
		accepted := current.State == worker.LaunchAccepted && current.OperationID == record.OperationID && current.Revision > record.Revision
		return &StartCommandError{Err: err, Accepted: accepted}
	}
	if _, err = targets.ExecuteChecked(executor, command); err != nil {
		return &StartCommandError{Err: err}
	}
	return nil
}

// StartCommandError reports that dispatch was attempted, even when checking
// the fence after a lost acknowledgement also failed.
type StartCommandError struct {
	Err error
	// Accepted means the fence confirmed this launch despite the command error.
	Accepted bool
}

func (e *StartCommandError) Error() string { return e.Err.Error() }
func (e *StartCommandError) Unwrap() error { return e.Err }

// StartFencedWorkerCommand carries the published identity to the detached worker.
func StartFencedWorkerCommand(locator *core.TargetsTargetLocator, workerRoot, bootInputs, operationID string, revision uint64) core.CommandSpec {
	config := bootInputs
	identity := []string{"--launch-id", operationID, "--launch-revision", strconv.FormatUint(revision, 10)}
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		args := append([]string{"launch", "--root", workerRoot, "--config", config}, identity...)
		if windows.Local() {
			args = append(args, "--accept-enclosing-job")
		}
		command := windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, args)
		command.Detaches = windows.Local()
		return command.WithPurpose("start detached Mjolnir worker").
			WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
	}
	binary := workerRoot + "/hel"
	// A launch attempt cannot touch the incumbent's diagnostics or socket.
	// The worker installs worker.log only after claiming worker.lock.
	attemptLog := "umask 077; hel_launch_log=" + core.PosixQuote(workerRoot+"/"+core.WorkerLaunchLogName(operationID)) + "; "
	worker := core.JoinRemoteCommand(append([]string{binary, "worker", "run", "--root", workerRoot, "--config", config}, identity...))
	var command core.CommandSpec
	if endpoint, ok := locator.ContainerEndpoint(); ok {
		// Even a loader failure is retained in the attempt-specific log.
		// Omit InContainerArgs so OverlayImageEnvironment can forward image shell options to agents.
		script := attemptLog + "exec " + worker + " >>\"$hel_launch_log\" 2>&1"
		command = endpoint.HostCommand(core.SshTrafficClassControl, core.EngineCommand(endpoint.Engine,
			[]string{"exec", "--detach", endpoint.ContainerID, "sh", "-c", script}))
	} else {
		script := attemptLog + "nohup " + worker + " >>\"$hel_launch_log\" 2>&1 </dev/null &"
		command = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script})
		// A local worker outlives the launch shell and inherits its process
		// group.
		command.Detaches = locator.Kind == core.TargetsTargetLocatorLocalBare
	}
	// Everything before this moves data into the target and reports as
	// Sync. Start begins here, with the daemon launch.
	return command.WithPurpose("start detached Mjolnir worker").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
}

// startupFailureContext is anyhow's `error.context(failure)` for a
// WorkerHarnessStartupFailure: it reads as "message: error", and errors.As
// finds the failure.
type startupFailureContext struct {
	failure core.WorkerHarnessStartupFailure
	err     error
}

func (e *startupFailureContext) Error() string { return e.failure.Message + ": " + e.err.Error() }
func (e *startupFailureContext) Unwrap() error { return e.err }

func (e *startupFailureContext) As(target any) bool {
	switch target := target.(type) {
	case *core.WorkerHarnessStartupFailure:
		*target = e.failure
		return true
	case **core.WorkerHarnessStartupFailure:
		failure := e.failure
		*target = &failure
		return true
	}
	return false
}

// WorkerProbeDiagnosis enriches an opaque handshake failure by running the
// installed worker binary directly in the target. This surfaces loader
// errors (for example a glibc-linked worker inside an older-glibc
// container) that a detached start swallows.
func WorkerProbeDiagnosis(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot, sessionID string, err error) error {
	if failure, ok := WorkerBinaryProbeFailure(executor, locator, workerRoot); ok {
		err = fmt.Errorf("%s: %w", failure, err)
	}
	probe, probeErr := DiagnoseWorkerEvidence(executor, locator, workerRoot, sessionID)
	if probeErr != nil {
		return fmt.Errorf("the worker could not be probed: %s: %w", probeErr, err)
	}
	diagnostic := probe.String()
	if probe.Exit != nil && probe.Exit.HarnessStartupFailure != nil {
		// The marker can differ from the surrounding exit reason. Keep it
		// outermost for callers to classify, with any private paths removed.
		return &startupFailureContext{
			failure: *ReportStartupFailure(sessionID, probe.Exit.HarnessStartupFailure),
			err:     fmt.Errorf("%s: %w", diagnostic, err),
		}
	}
	return fmt.Errorf("%s: %w", diagnostic, err)
}

// WorkerBinaryProbeFailure is why the installed worker binary fails to run
// in the target; false when it runs.
func WorkerBinaryProbeFailure(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (string, bool) {
	var binary string
	var command core.CommandSpec
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		binary = windows.WorkerBinary(workerRoot)
		if windows.Local() {
			command = core.NewCommandSpec(binary, []string{"--version"})
		} else {
			command = core.SSHWindowsDirectCommandInHome(core.SshTrafficClassControl, windows.SSH, []string{binary, "--version"})
		}
	} else {
		binary = workerRoot + "/hel"
		command = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{binary, "--version"})
	}
	command = command.WithPurpose("probe installed worker binary")
	output, err := executor.Execute(&command)
	if err != nil {
		return "worker probe failed: " + err.Error(), true
	}
	if output.Status == 0 {
		return "", false
	}
	stderr := strings.TrimSpace(lossyText(output.Stderr))
	stdout := strings.TrimSpace(lossyText(output.Stdout))
	detail := "the process exited unsuccessfully without output"
	if stderr != "" {
		detail = stderr
	} else if stdout != "" {
		detail = stdout
	}
	return fmt.Sprintf("worker binary %s fails to run in the target: %s; "+
		"if this is a loader/glibc error, provide a musl worker "+
		"(cargo build --release --target <arch>-unknown-linux-musl "+
		"-p brokk-mj-worker --bin mj-worker, "+
		"or set MJ_WORKER_BINARY/MJ_WORKER_DIR)", binary, detail), true
}

// WorkerProbe is what one probe of a starting or dead worker found.
//
// The probe script prints exactly this document: the worker's own startup
// and exit records, inserted unchanged, and the live processes for its
// root. All three facts come from one command, because on a container or
// SSH target every probe costs a round trip. `worker probe` takes them in
// one look: with the root's lock free, the records read under it; with the
// lock held, the holder's pid and records it had throughout the read; with
// no lock file, records no worker taking the lock wrote (runProbe). A root
// whose binaries predate `worker probe` is read without the lock: there a
// second document holds the records read again after the processes, and
// parseWorkerProbe applies it.
type WorkerProbe struct {
	// Startup is `worker-startup.json`, when the worker wrote one.
	Startup *WorkerStartupRecord `json:"startup"`
	// Exit is `worker-exit.json`: the worker recorded its own death.
	Exit *WorkerExitRecord `json:"exit"`
	// Pids are the live worker processes for this root, the recorded one
	// first.
	Pids          []uint32 `json:"pids"`
	Holder        string   `json:"holder,omitempty"`
	HolderError   string   `json:"holder_error,omitempty"`
	EvidenceError string   `json:"-"`
}

// UnmarshalJSON decodes as serde's derived Deserialize does: `pids` is
// required, the records may be missing or null. The exit record decodes
// through ReadWorkerExitRecord, so a probe's embedded padded `null` is no
// record, like every other exit-record reader.
func (p *WorkerProbe) UnmarshalJSON(data []byte) error {
	var wire struct {
		Startup     *WorkerStartupRecord `json:"startup"`
		Exit        json.RawMessage      `json:"exit"`
		Pids        *[]uint32            `json:"pids"`
		Holder      string               `json:"holder"`
		HolderError string               `json:"holder_error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Pids == nil {
		return errors.New("missing field `pids`")
	}
	var exit *WorkerExitRecord
	if len(wire.Exit) > 0 {
		var err error
		exit, err = ReadWorkerExitRecord(wire.Exit)
		if err != nil {
			return err
		}
	}
	*p = WorkerProbe{Startup: wire.Startup, Exit: exit, Pids: *wire.Pids, Holder: wire.Holder, HolderError: wire.HolderError}
	return nil
}

type WorkerStartupRecord struct {
	LaunchID string `json:"launch_id"`
	// Step is the latest step the worker reached.
	Step string `json:"step"`
	// Steps is the ordered startup history; older workers recorded only the
	// latest step.
	Steps []WorkerStartupStep `json:"steps"`
}

// UnmarshalJSON decodes as serde's derived Deserialize does: `step` is
// required and `steps` defaults to empty.
func (r *WorkerStartupRecord) UnmarshalJSON(data []byte) error {
	var wire struct {
		LaunchID string              `json:"launch_id"`
		Step     *string             `json:"step"`
		Steps    []WorkerStartupStep `json:"steps"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Step == nil {
		return errors.New("missing field `step`")
	}
	*r = WorkerStartupRecord{LaunchID: wire.LaunchID, Step: *wire.Step, Steps: wire.Steps}
	return nil
}

type WorkerStartupStep struct {
	Step string `json:"step"`
}

// UnmarshalJSON decodes as serde's derived Deserialize does: `step` is
// required.
func (s *WorkerStartupStep) UnmarshalJSON(data []byte) error {
	var wire struct {
		Step *string `json:"step"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Step == nil {
		return errors.New("missing field `step`")
	}
	s.Step = *wire.Step
	return nil
}

func (r *WorkerStartupRecord) reached(step string) bool {
	if r.Step == step {
		return true
	}
	for _, entry := range r.Steps {
		if entry.Step == step {
			return true
		}
	}
	return false
}

type WorkerExitRecord struct {
	LaunchID string `json:"launch_id"`
	Reason   string `json:"reason"`
	// Refusal is a sentence the worker wrote for whoever asked, when it
	// stopped on a precondition the caller can fix rather than on an
	// internal failure.
	Refusal *string `json:"refusal"`
	// At is when the worker stopped, as RFC 3339.
	At                    *string                           `json:"at"`
	NoSpace               *bool                             `json:"no_space,omitempty"`
	HarnessStartupFailure *core.WorkerHarnessStartupFailure `json:"harness_startup_failure"`
}

// UnmarshalJSON decodes as serde's derived Deserialize does: `reason` is
// required and the rest default to absent.
func (r *WorkerExitRecord) UnmarshalJSON(data []byte) error {
	type record WorkerExitRecord
	var wire struct {
		record
		Reason *string `json:"reason"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Reason == nil {
		return errors.New("missing field `reason`")
	}
	*r = WorkerExitRecord(wire.record)
	r.Reason = *wire.Reason
	return nil
}

// Timestamp is At as epoch seconds; false when absent, unreadable or
// before the epoch.
func (r *WorkerExitRecord) Timestamp() (uint64, bool) {
	if r.At == nil {
		return 0, false
	}
	at, err := time.Parse(time.RFC3339, *r.At)
	if err != nil || at.Unix() < 0 {
		return 0, false
	}
	return uint64(at.Unix()), true
}

// ReportsNoSpace tells the storage owner about a failed write. Older workers
// could leave the only disk-full diagnostic in the bridge stderr in Reason,
// even when they also recorded a startup failure.
func (r *WorkerExitRecord) ReportsNoSpace() bool {
	failure := r.HarnessStartupFailure
	if failure != nil && failure.NoSpace != nil {
		return *failure.NoSpace
	}
	if r.NoSpace != nil {
		return *r.NoSpace
	}
	return (failure != nil && core.ReportsNoSpace(failure.Message)) || core.ReportsNoSpace(r.Reason)
}

const missingWorkingDirectory = "the worker working directory is missing"

// WorkspaceMissingDetail points to the private diagnostic. Only the store
// deciding the session's fate knows whether a recovery copy can restore it.
func WorkspaceMissingDetail(sessionID string) string {
	return WithWorkspaceTrace(sessionID, missingWorkingDirectory)
}

// WorkspaceObstructedDetail gives recovery steps without exposing the private path.
func WorkspaceObstructedDetail(sessionID string) string {
	return fmt.Sprintf("the worker working directory is not a directory; restore the directory, then resume the session, or run `%s` on the computer that runs Mjolnir to see why", core.MjCommand("trace --session "+sessionID))
}

// WithWorkspaceTrace adds the same trace command before and after the
// recovery-copy decision.
func WithWorkspaceTrace(sessionID, detail string) string {
	return fmt.Sprintf("%s; run `%s` on the computer that runs Mjolnir to see which directory is missing", detail, core.MjCommand("trace --session "+sessionID))
}

// ReportStartupFailure keeps the marker but replaces the worker's private
// directory and OS error before a lifecycle operation can publish either.
func ReportStartupFailure(sessionID string, failure *core.WorkerHarnessStartupFailure) *core.WorkerHarnessStartupFailure {
	if !failure.WorkingDirectoryUnavailable() {
		return failure
	}
	slog.Warn("worker working directory is missing", "session_id", sessionID, "failure", failure.Message)
	public := *failure
	if public.NoSpace == nil {
		public.NoSpace = new(failure.IsNoSpace())
	}
	public.Message = WorkspaceMissingDetail(sessionID)
	return &public
}

// HarnessFailedToOpen is the marked failure of a harness that could not
// open its session, which starting the same harness again would only
// repeat. Nil when there is none.
//
// A harness that failed to open for lack of space is a disk-full exit
// instead: the storage owner restarts it once space returns, and the same
// record still holds the marker then. That is judged by the failure's own
// cause, because Reason also carries the bridge's stderr, which can mention
// an earlier, unrelated full disk.
func (r *WorkerExitRecord) HarnessFailedToOpen() *core.WorkerHarnessStartupFailure {
	if r == nil || r.HarnessStartupFailure == nil || r.HarnessStartupFailure.IsNoSpace() {
		return nil
	}
	return r.HarnessStartupFailure
}

// ClientCause is why the worker stopped, worded for a client: the refusal the
// worker wrote for whoever asked, else the first line of Reason. Later lines
// of Reason hold the ACP bridge's stderr tail (worker.WorkerExitReason), which
// is raw harness output and must not leave the daemon. "" when the record
// says nothing.
func (r *WorkerExitRecord) ClientCause() string {
	if r == nil {
		return ""
	}
	if r.HarnessStartupFailure.WorkingDirectoryUnavailable() {
		return missingWorkingDirectory
	}
	if r.Refusal != nil {
		if text := strings.TrimSpace(*r.Refusal); text != "" {
			return text
		}
	}
	first, _, _ := strings.Cut(r.Reason, "\n")
	return strings.TrimSpace(first)
}

func (p *WorkerProbe) Accepting() bool {
	return p.Startup != nil && p.Startup.reached("serving")
}

func (p *WorkerProbe) ReachedSocket() bool {
	return p.Startup != nil && (p.Startup.reached("bind-socket") || p.Startup.reached("serving"))
}

func (p *WorkerProbe) Alive() bool {
	return p.Holder == "held" || p.Holder == "unknown" || len(p.Pids) != 0
}

// Step is the latest startup step; false when the worker recorded none.
func (p *WorkerProbe) Step() (string, bool) {
	if p.Startup == nil {
		return "", false
	}
	return p.Startup.Step, true
}

// String is one sentence naming what the worker did: its recorded exit
// reason, or whether it is running and the step it last reached (Rust:
// Display).
func (p *WorkerProbe) String() string {
	if p.Holder == "unknown" {
		return "the worker ownership is unknown: " + p.HolderError
	}
	if p.Exit != nil && !p.Alive() {
		if p.Exit.HarnessStartupFailure.WorkingDirectoryUnavailable() {
			return "the worker exited: " + missingWorkingDirectory
		}
		return "the worker exited: " + p.Exit.Reason
	}
	step, stepped := p.Step()
	switch {
	case p.Alive() && stepped:
		return "the worker is running; its last startup step was " + core.RustDebugString(step)
	case p.Alive():
		return "the worker is running and recorded no startup step"
	case stepped:
		return "the worker process is gone; it reached the startup step " + core.RustDebugString(step) +
			" and left no exit record"
	default:
		return "the worker process is gone and recorded no startup step"
	}
}

// ProbeWorker reads the worker's startup record, exit record and live
// processes from the target. The process state distinguishes a worker that
// died early from one that is still running but never accepted a relay
// connection, so it must be read before the caller stops the worker.
//
// A target that cannot be asked, or a record that does not parse, is an
// error: the caller must not mistake it for a worker with nothing to
// report.
//
// Windows decisions come from the installed worker control; store records are
// independent evidence. POSIX probes may stage a control worker.
func ProbeWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string) (*WorkerProbe, error) {

	layout, err := SettledWorkerRootLayout(executor, locator, workerRoot, "")
	if err != nil {
		return nil, err
	}
	if localWindows(locator) {
		return localWindowsWorkerProbeRecords(workerRoot, layout.StartupEvidence, layout.ExitEvidence)
	}
	if WindowsHost(locator) != nil {
		return windowsProbeEvidence(executor, locator, workerRoot, layout)
	}
	plan, err := targets.NewWorkerControlPlan("probe worker state",
		[]targets.ControlCommand{workerProbeCommand(locator, workerRoot, layout)}, locator, sessionID)
	if err != nil {
		return nil, err
	}
	outputs, err := plan.Execute(executor, ControlWorker{})
	if err != nil {
		return nil, fmt.Errorf("the worker probe failed: %w", err)
	}
	if len(outputs) == 0 {
		return nil, errors.New("the worker probe produced no output")
	}
	return parseWorkerProbe(&outputs[len(outputs)-1])
}

// ProbeLegacyWorker reads the evidence of a pre-fence launch during cutover.
func ProbeLegacyWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string, layout WorkerEvidence) (*WorkerProbe, error) {
	if localWindows(locator) {
		return localWindowsWorkerProbeRecords(workerRoot, layout.StartupFile, layout.ExitFile)
	}
	if WindowsHost(locator) != nil {
		output, err := RunWindowsWorkerProbeWithLayout(executor, locator, workerRoot, "probe", core.WorkerRootLayout{StartupEvidence: layout.StartupFile, ExitEvidence: layout.ExitFile}, false)
		if err != nil {
			return nil, err
		}
		return parseWindowsProbe(output.Stdout)
	}
	command := workerProbeScriptWithRecords(workerRoot, layout.StartupFile, layout.ExitFile).IntoCommand(func(script string) core.CommandSpec {
		return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).WithPurpose("probe worker state")
	})
	spec := command.UnstagedCommand()
	output, err := targets.ExecuteChecked(executor, spec)
	if err != nil {
		return nil, err
	}
	return parseWorkerProbe(&output)
}

// DiagnoseWorkerEvidence selects evidence from the root and filters fenced records.
func DiagnoseWorkerEvidence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, sessionID string) (*WorkerProbe, error) {
	rootLayout, err := SettledWorkerRootLayout(executor, locator, root, "")
	if err != nil {
		return nil, err
	}
	layout := WorkerEvidenceLayout(rootLayout.RequireLaunchID)
	if !layout.RequireLaunchID {
		return ProbeLegacyWorker(executor, locator, sessionID, root, layout)
	}
	probe, err := diagnoseWorkerReadOnly(executor, locator, root, rootLayout)
	if err != nil {
		return nil, err
	}
	if probe.Startup != nil || probe.Exit != nil {
		id, err := ExpectedWorkerLaunchID(executor, locator, root, sessionID)
		if err != nil {
			return nil, err
		}
		probe.KeepLaunchEvidence(id)
	}
	return probe, nil
}

// DiagnoseWorkerReadOnly is ProbeWorker for a diagnosis that only reports:
// it never installs and never waits on the worker store. When nothing in
// the root serves the probe, the diagnosis says so as its finding.
func DiagnoseWorkerReadOnly(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (*WorkerProbe, error) {
	layout, err := SettledWorkerRootLayout(executor, locator, workerRoot, "")
	if err != nil {
		return nil, err
	}
	return diagnoseWorkerReadOnly(executor, locator, workerRoot, layout)
}

func diagnoseWorkerReadOnly(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, layout core.WorkerRootLayout) (*WorkerProbe, error) {

	if localWindows(locator) {
		return localWindowsWorkerProbeRecords(workerRoot, layout.StartupEvidence, layout.ExitEvidence)
	}
	if WindowsHost(locator) != nil {
		return windowsProbeEvidence(executor, locator, workerRoot, layout)
	}
	command := workerProbeCommand(locator, workerRoot, layout).UnstagedCommand()
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status == targets.WorkerControlUnstagedStatus {
		return nil, errors.New(strings.TrimSpace(lossyText(output.Stderr)))
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("the worker probe exited with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	return parseWorkerProbe(&output)
}

// windowsProbeEvidence returns one coherent ownership and record observation.
func windowsProbeEvidence(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, layout core.WorkerRootLayout) (*WorkerProbe, error) {
	output, err := RunWindowsWorkerProbeWithLayout(executor, locator, root, "probe", layout, false)
	if err != nil {
		return nil, err
	}
	return parseWindowsProbe(output.Stdout)
}

func parseWindowsProbe(data []byte) (*WorkerProbe, error) {
	var evidence WorkerProbe
	if err := json.Unmarshal(data, &evidence); err != nil {
		return nil, fmt.Errorf("decode worker evidence: %w", err)
	}
	switch evidence.Holder {
	case "held":
		for _, pid := range evidence.Pids {
			if pid == 0 {
				return nil, errors.New("worker evidence contains invalid pid")
			}
		}
	case "free", "missing":
		if len(evidence.Pids) != 0 {
			return nil, errors.New("unheld worker evidence contains pids")
		}
	default:
		return nil, fmt.Errorf("worker evidence lacks a valid ownership result: %q", evidence.Holder)
	}
	return &evidence, nil
}

// windowsMissingControl proves both an absent executable and an unheld root.
// It never publishes a build; lack of a runnable helper remains unknown.
func windowsMissingControl(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (bool, error) {
	output, err := RunWindowsWorkerProbeForRecovery(executor, locator, root, "missing-control")
	return interpretWindowsMissingControl(output, err)
}

func windowsMissingControlForRecovery(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (bool, error) {
	output, err := runWindowsWorkerProbe(executor, locator, root, "missing-control", true)
	return interpretWindowsMissingControl(output, err)
}

func interpretWindowsMissingControl(output core.CommandOutput, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		return false, fmt.Errorf("missing-control failed: %s", output.Stderr)
	}
	switch strings.TrimSpace(string(output.Stdout)) {
	case "missing":
		return true, nil
	case "occupied":
		return false, errors.New("worker root is occupied")
	default:
		return false, fmt.Errorf("invalid missing-control response %q", output.Stdout)
	}
}

func workerProbeCommand(locator *core.TargetsTargetLocator, workerRoot string, layout core.WorkerRootLayout) targets.ControlCommand {

	return workerProbeScriptWithRecords(workerRoot, layout.StartupEvidence, layout.ExitEvidence).IntoCommand(func(script string) core.CommandSpec {
		return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).
			WithPurpose("probe worker state")
	})
}

func parseWorkerProbe(output *core.CommandOutput) (*WorkerProbe, error) {
	var probe WorkerProbe
	documents := json.NewDecoder(bytes.NewReader(output.Stdout))
	if err := documents.Decode(&probe); err != nil {
		return nil, fmt.Errorf("read the worker probe: %s: %w", strings.TrimSpace(lossyText(output.Stdout)), err)
	}
	// Only the unlocked probe of an older root prints a second document. It
	// only updates the first. It can be unreadable, because another launch
	// may be replacing the records; the first then stands.
	var last struct {
		Startup *WorkerStartupRecord `json:"startup"`
		Exit    *WorkerExitRecord    `json:"exit"`
	}
	if documents.Decode(&last) == nil && probe.HolderError == "" && !probe.Alive() {
		probe.takeLastRecords(last.Startup, last.Exit)
	}
	return &probe, nil
}

// takeLastRecords replaces the records of a launch that had finished when
// the probe found the root's lock free with the ones read after that, which
// are final. Only a launch the probe already had a record of had taken the
// lock before then. Any other may hold it now, even with an exit record,
// because a worker writes that before it shuts down; calling it dead would
// race with its restart, so the next probe reports it. Records without a
// launch ID cannot be told apart and are left alone.
func (p *WorkerProbe) takeLastRecords(startup *WorkerStartupRecord, exit *WorkerExitRecord) {
	finished := func(launch string) bool {
		return launch != "" && (p.Startup != nil && p.Startup.LaunchID == launch || p.Exit != nil && p.Exit.LaunchID == launch)
	}
	takeStartup, takeExit := startup != nil && finished(startup.LaunchID), exit != nil && finished(exit.LaunchID)
	if takeStartup {
		p.Startup = startup
	}
	if takeExit {
		p.Exit = exit
	}
}

// workerProbeScriptWithRecords is the shell half of ProbeWorker and
// DiagnoseWorkerReadOnly. It asks `worker probe` from the root (one look
// under the root's lock), and only when no binary in the root serves it,
// from a build that predates it, runs workerUnlockedProbeScript. Neither
// installs anything.
func workerProbeScriptWithRecords(workerRoot, startupFile, exitFile string) targets.ControlScript {
	unlocked := workerUnlockedProbeScript(workerRoot, startupFile, exitFile)
	return targets.WorkerDaemonProbeScript(workerRoot, startupFile, exitFile, "hel_probe_unlocked; exit $?").MapScript(func(probe string) string {
		return "hel_probe_unlocked() {\n" + unlocked.UnstagedScript() + "}\n" + probe
	})
}

// workerUnlockedProbeScript reads the records without the root's lock. The
// records are JSON the worker wrote, so they are inserted as they are;
// everything else it prints is a number. The live pid is the holder of the
// worker lock, the same fact the liveness probe reports. A worker can write
// its last records and exit while the script asks for the holder, so the
// script then reads them again. That read may fail; it must not fail the
// probe.
func workerUnlockedProbeScript(workerRoot, startupFile, exitFile string) targets.ControlScript {
	return targets.WorkerDaemonHolderScript(workerRoot).MapScript(func(holder string) string {
		return "hel_root=" + core.PosixQuote(workerRoot) + "\n" +
			"hel_record() {\n" +
			"    if [ -s \"$1\" ]; then cat \"$1\"; else printf null; fi\n" +
			"}\n" +
			"printf '{\"startup\":'\n" +
			"hel_record \"$hel_root/" + startupFile + "\"\n" +
			"printf ',\"exit\":'\n" +
			"hel_record \"$hel_root/" + exitFile + "\"\n" +
			"printf ',\"pids\":['\n" +
			holder + "\n" +
			"printf ']}\\n{\"exit\":'\n" +
			"hel_record \"$hel_root/" + exitFile + "\" || true\n" +
			"printf ',\"startup\":'\n" +
			"hel_record \"$hel_root/" + startupFile + "\" || true\n" +
			"printf '}\\n'\n"
	})
}

// FailureLine is a failure on one line, for a session's error field: the
// first line of each cause. A worker's exit reason can carry its bridge's
// stderr after the first line; the caller logs the full chain.
func FailureLine(err error) string {
	var lines []string
	for _, cause := range failureChain(err) {
		line, _, _ := strings.Cut(cause, "\n")
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, ": ")
}

// failureChain is err's causes from the outermost in, each without the
// causes it wraps, as anyhow's chain() lists them: a layer `context: cause`
// made with %w is "context" followed by the chain of cause. A layer whose
// text does not end with its cause's is kept whole and ends the chain.
func failureChain(err error) []string {
	var causes []string
	for err != nil {
		text := err.Error()
		next := errors.Unwrap(err)
		if next == nil {
			return append(causes, text)
		}
		own, ok := strings.CutSuffix(text, ": "+next.Error())
		if !ok {
			return append(causes, text)
		}
		causes = append(causes, own)
		err = next
	}
	return causes
}

// RunWindowsWorkerProbeOperation reads evidence without publication or downloads.
func RunWindowsWorkerProbeOperation(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, mode string) (core.CommandOutput, error) {
	return runWindowsWorkerProbe(executor, locator, root, mode, false)
}

// RunWindowsWorkerProbeForRecovery requests preparation only when the host helper is missing.
func RunWindowsWorkerProbeForRecovery(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, mode string) (core.CommandOutput, error) {
	return runWindowsWorkerProbe(executor, locator, root, mode, true)
}

// RunWindowsWorkerProbeWithLayout passes the selected names to the pinned worker.
func RunWindowsWorkerProbeWithLayout(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, mode string, layout core.WorkerRootLayout, recovery bool) (core.CommandOutput, error) {
	args := []string{"windows-probe", "--root", root, "--mode", mode}
	switch mode {
	case "settings":
		args = append(args, "--settings-name", layout.Settings)
	case "exit":
		args = append(args, "--exit-name", layout.ExitEvidence)
	case "probe":
		args = append(args, "--startup-name", layout.StartupEvidence, "--exit-name", layout.ExitEvidence)
	default:
		return core.CommandOutput{}, fmt.Errorf("unsupported named Windows probe mode %q", mode)
	}
	output, err := runWindowsWorkerOperation(executor, locator, args, recovery)
	if err != nil {
		return output, err
	}
	if output.Status != 0 {
		return output, fmt.Errorf("Windows worker %s probe exited with status %d: %s", mode, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	return output, nil
}

func runWindowsWorkerProbe(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, mode string, recovery bool) (core.CommandOutput, error) {
	return runWindowsWorkerOperation(executor, locator, []string{"windows-probe", "--root", root, "--mode", mode}, recovery)
}

// RunWindowsWorkerOperation runs the daemon's pinned Windows build without
// publishing or waiting for the worker store. It is safe on cleanup paths.
func RunWindowsWorkerOperation(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string) (core.CommandOutput, error) {
	return runWindowsWorkerOperation(executor, locator, args, false)
}

// RunWindowsWorkerOperationForRecovery reports a confirmed missing executable
// as ErrWindowsWorkerNeedsPreparation, without publishing or retrying work.
func RunWindowsWorkerOperationForRecovery(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string) (core.CommandOutput, error) {
	return runWindowsWorkerOperation(executor, locator, args, true)
}

func runWindowsWorkerOperation(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string, recovery bool) (core.CommandOutput, error) {
	runner, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return runner.run(args, false, recovery)
}

// NewPinnedWindowsStoreRunnerReadOnly uses the daemon's pinned digest without
// downloading, publishing or waiting on the target store lock.
func NewPinnedWindowsStoreRunnerReadOnly(executor core.CommandExecutor, locator *core.TargetsTargetLocator) (*WindowsStoreRunner, error) {
	_, digest, err := windowsPinnedSource(context.Background(), executor, locator, false)
	if err != nil {
		return nil, err
	}
	return newWindowsStoreRunnerReadOnlyDigest(executor, locator, digest), nil
}

// RunWindowsStoreOperationWithInput runs the already prepared helper with input.
func (ControlWorker) RunWindowsStoreOperationWithInput(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string, input []byte) (core.CommandOutput, error) {
	runner, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
	if err != nil {
		return core.CommandOutput{}, err
	}
	output, err := runner.RunWithBytes(args, input)
	if errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return output, fmt.Errorf("%w: %w", targets.ErrWindowsHelperUnavailable, err)
	}
	return output, err
}

// RunWindowsStoreOperationWithInputFile streams a local file to the pinned helper.
func (ControlWorker) RunWindowsStoreOperationWithInputFile(executor core.CommandExecutor, locator *core.TargetsTargetLocator, args []string, path string) (core.CommandOutput, error) {
	runner, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
	if err != nil {
		return core.CommandOutput{}, err
	}
	output, err := runner.RunWithInput(args, path)
	if errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return output, fmt.Errorf("%w: %w", targets.ErrWindowsHelperUnavailable, err)
	}
	return output, err
}
