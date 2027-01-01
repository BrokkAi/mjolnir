// Port of mj-controller/src/controller/lifecycle/origin_delta.rs.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// One poll of the original worker during a stop.
//
//sumtype:decl
type workerPoll interface{ isWorkerPoll() }

type workerPollExited struct{}

type workerPollAlive struct {
	value *core.SuspendProgress
}

func (workerPollExited) isWorkerPoll() {}
func (workerPollAlive) isWorkerPoll()  {}

type originDeltaSuspend struct {
	controller           *Controller
	move                 *core.MoveOperation
	sessionID            string
	backend              core.TargetsTargetLocator
	root                 string
	checkout             string
	attached             bool
	skipCheckoutHolders  bool
	childSessions        []string
	operation            string
	restart              *string
	requestRecordedField bool
	acceptedField        bool
}

// lifecycleReasonContext is anyhow's `error.context(reason)` for a
// LifecycleFailureReason: it reads as "reason: error", and errors.As finds
// the reason, as `downcast_ref` does.
type lifecycleReasonContext struct {
	reason sessiontypes.LifecycleFailureReason
	err    error
}

func (e *lifecycleReasonContext) Error() string { return e.reason.String() + ": " + e.err.Error() }
func (e *lifecycleReasonContext) Unwrap() error { return e.err }

func (e *lifecycleReasonContext) As(target any) bool {
	if reason, ok := target.(*sessiontypes.LifecycleFailureReason); ok {
		*reason = e.reason
		return true
	}
	return false
}

// Rust: `error.context(LifecycleFailureReason::..)`.
func withLifecycleFailureReason(err error, reason sessiontypes.LifecycleFailureReason) error {
	return &lifecycleReasonContext{reason: reason, err: err}
}

// Rust: `anyhow!("{error:#}")`: the whole chain, joined by ": ".
func alternateErrorText(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
}

// A relay rejection of InvalidState means the cut moved: the stop is deferred
// rather than failed. Any other error is returned unchanged as the first
// result; the second is the deferral, which the caller returns.
func quiesceRejection(errorArg error) (error, error) {
	var rejected *sessionruntime.RelayRejected
	if errors.As(errorArg, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidState {
		deferred := CheckpointDeferredHarnessBusy()
		return nil, &deferred
	}
	return errorArg, nil
}

// Returns once daemon shutdown interrupts the executor, or when ctx ends.
func untilShutdown(ctx context.Context, executor core.CommandExecutor) {
	for !executor.ShutdownInterrupted() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Returns once a person cancels the operation or daemon shutdown interrupts
// the executor, or when ctx ends.
func untilInterrupted(ctx context.Context, executor core.CommandExecutor) {
	for !(executor.CancellationRequested() || executor.ShutdownInterrupted()) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func quiescenceHandedOff() error {
	return withLifecycleFailureReason(errors.New("cut-checked quiescence was handed off"), sessiontypes.LifecycleFailureReasonSuspendPending)
}

// Read `names` under `root` at the worker's target, one `Option` per name:
// `None` when the file does not exist. Everything one decision needs is read
// in one command (a local worker reads the files directly), so callers read
// a fresh batch at each decision point and consume it at once; a batch kept
// across a worker upgrade, a delivery readback, a wait, or a start would be
// stale.
func readWireBatch(backend *core.TargetsTargetLocator, sessionID string, root string, names []string, purpose string, executor core.CommandExecutor) ([]*[]byte, error) {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).ReadSuspendRecords(executor, sessionID, root, names, purpose)
}

func decodeWire[T any](root string, name string, bytesArg *[]byte) (T, bool, error) {
	var value T
	if bytesArg == nil {
		return value, false, nil
	}
	if err := json.Unmarshal(*bytesArg, &value); err != nil {
		var zero T
		return zero, false, fmt.Errorf("decode %s/%s: %w", root, name, err)
	}
	return value, true, nil
}

func readWireBytes(backend *core.TargetsTargetLocator, sessionID, root, name string, executor core.CommandExecutor) (*[]byte, error) {
	answers, err := readWireBatch(backend, sessionID, root, []string{name}, "read suspend record "+name, executor)
	if err != nil {
		return nil, err
	}
	if len(answers) != 1 {
		return nil, fmt.Errorf("read stop record %s: unexpected answer count", name)
	}
	return answers[0], nil
}

func readWire[T any](backend *core.TargetsTargetLocator, sessionID string, root string, name string, executor core.CommandExecutor) (T, bool, error) {
	data, err := readWireBytes(backend, sessionID, root, name, executor)
	if err != nil {
		var zero T
		return zero, false, err
	}
	return decodeWire[T](root, name, data)
}

// readWorkerExitRecord reads one worker exit record through
// workerstaging.ReadWorkerExitRecord, the one decoding for exit records:
// a missing file and the launch fence's padded `null` placeholder both
// mean no record was written.
func readWorkerExitRecord(backend *core.TargetsTargetLocator, sessionID string, root string, name string, executor core.CommandExecutor) (*workerstaging.WorkerExitRecord, bool, error) {
	data, err := readWireBytes(backend, sessionID, root, name, executor)
	if err != nil || data == nil {
		return nil, false, err
	}
	record, err := workerstaging.ReadWorkerExitRecord(*data)
	if err != nil {
		return nil, false, fmt.Errorf("decode %s/%s: %w", root, name, err)
	}
	return record, record != nil, nil
}

func writeWire(backend *core.TargetsTargetLocator, sessionID string, root string, name string, value any, executor core.CommandExecutor) error {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).WriteSuspendRecord(executor, sessionID, root, name, value)
}

func removeWireFiles(backend *core.TargetsTargetLocator, sessionID string, root string, names []string, executor core.CommandExecutor) error {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).ClearSuspendRecords(executor, sessionID, root, names)
}

func readLaunchConfig(backend *core.TargetsTargetLocator, sessionID string, root string, executor core.CommandExecutor) (core.WorkerLaunchConfig, []byte, error) {
	layout, err := workerstaging.SettledWorkerRootLayout(executor, backend, root, "")
	if err != nil {
		return core.WorkerLaunchConfig{}, nil, err
	}
	name := layout.Settings
	if windows, ok := targets.WindowsTargetOf(backend); ok && !windows.Local() {
		output, err := workerstaging.RunWindowsWorkerProbeWithLayout(executor, backend, root, "settings", layout, false)
		if err != nil {
			return core.WorkerLaunchConfig{}, nil, err
		}
		launch, _, err := decodeWire[core.WorkerLaunchConfig](root, name, &output.Stdout)
		return launch, output.Stdout, err
	}
	answers, err := readWireBatch(backend, sessionID, root, []string{name}, "read current worker settings", executor)
	if err != nil {
		return core.WorkerLaunchConfig{}, nil, err
	}
	index := 0
	launch, present, err := decodeWire[core.WorkerLaunchConfig](root, name, answers[index])
	if err != nil {
		return core.WorkerLaunchConfig{}, nil, err
	}
	if !present {
		return core.WorkerLaunchConfig{}, nil, fmt.Errorf("read %s/%s: file not found", root, name)
	}
	return launch, *answers[index], nil
}

func workerIdentityIsAlive(backend *core.TargetsTargetLocator, sessionID string, root string, worker core.WorkerIdentity, executor core.CommandExecutor, allowUnsupported bool) (bool, error) {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).SuspendIdentityAlive(executor, sessionID, root, worker, allowUnsupported)
}

func managedOriginOverride(worktree *core.ManagedWorktree) (string, bool) {
	if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); !local {
		return "", false
	}
	hasOrigin, err := checkpoint.LiveCheckoutHasOrigin(checkpoint.SystemGit{}, worktree.WorktreeRoot)
	if err != nil || hasOrigin {
		return "", false
	}
	// The override is recorded as the origin that restore clones and
	// fetches from, so ask what Git's local transport opens for the path:
	// it accepts a bare repository and never looks in a parent directory,
	// as `git -C <path> rev-parse` does (#3331).
	repository, err := checkpoint.LocalTransportRepository(checkpoint.SystemGit{}, checkpoint.LocalRegularFile, "/", worktree.SourceRepository)
	if err != nil || repository == "" {
		return "", false
	}
	return worktree.SourceRepository, true
}

var allSuspendWireFiles = []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerSuspendReceipt, core.WorkerSuspendProgress, core.WorkerSuspendRestart}

// Clear any OriginDelta suspend request, receipt, and progress wire files left
// in `backend`'s worker root for `session_id` so a subsequent Resume and later
// Suspend cannot mistake an abandoned Move's records for a fresh quiescence.
func clearSuspendRecordsAtTarget(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) error {
	root, err := core.WorkerRoot(backend, sessionID)
	if err != nil {
		return err
	}
	return removeWireFiles(backend, sessionID, root, allSuspendWireFiles, executor)
}

// The checkouts whose `origin` remote decides whether a new suspend captures
// OriginDelta.
//
//sumtype:decl
type originPlan interface{ isOriginPlan() }

type originPlanNotApplicable struct{}

type originPlanWorktree struct {
	worktree     *core.ManagedWorktree
	repositories []string
}

type originPlanWorkspace struct {
	repositories []string
}

func (originPlanNotApplicable) isOriginPlan() {}
func (originPlanWorktree) isOriginPlan()      {}
func (originPlanWorkspace) isOriginPlan()     {}

// Rust: `OriginPlan::for_session`.
func originPlanForSession(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (originPlan, error) {
	checkout, err := controller.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	switch checkout := checkout.(type) {
	case core.CheckoutManagedWorktree:
		if !checkout.Worktree.UsesOriginDeltaSuspend() {
			return originPlanNotApplicable{}, nil
		}
		return originPlanWorktree{
			worktree:     checkout.Worktree,
			repositories: []string{checkout.Worktree.WorktreeRoot},
		}, nil
	case core.CheckoutManagedWorkspace:
		session := controller.State.Sessions.GetShared(sessionID)
		if session == nil {
			return nil, fmt.Errorf("unknown session %s", sessionID)
		}
		bundle := session.ProjectBundle(&controller.Config)
		if bundle == nil {
			return originPlanNotApplicable{}, nil
		}
		if len(bundle.Repositories) == 0 {
			return originPlanNotApplicable{}, nil
		}
		workspaceRoot := targets.WorkspaceRoot(backend, session.ContainerWorkspace, session.ID)
		repositories := make([]string, 0, len(bundle.Repositories))
		for _, repository := range bundle.Repositories {
			repositories = append(repositories, core.Join(workspaceRoot, repository.Destination))
		}
		return originPlanWorkspace{repositories: repositories}, nil
	case core.CheckoutAttached, core.CheckoutBorrowed:
		return originPlanNotApplicable{}, nil
	}
	panic(fmt.Sprintf("unclassified checkout %T", checkout))
}

// Rust: `OriginPlan::repositories`.
func originPlanRepositories(self originPlan) []string {
	switch self := self.(type) {
	case originPlanWorktree:
		return self.repositories
	case originPlanWorkspace:
		return self.repositories
	case originPlanNotApplicable:
		return nil
	}
	panic(fmt.Sprintf("unclassified origin plan %T", self))
}

// `origins` answers, in order, whether each repository has an `origin`
// remote; it may stop after the first repository that has none.
// Rust: `OriginPlan::decide`.
func originPlanDecide(self originPlan, origins []bool) (bool, error) {
	switch self := self.(type) {
	case originPlanWorktree:
		if len(origins) != 0 && origins[0] {
			return true, nil
		}
		_, overridden := managedOriginOverride(self.worktree)
		return overridden, nil
	case originPlanWorkspace:
		return len(origins) == len(self.repositories) && !slices.Contains(origins, false), nil
	case originPlanNotApplicable:
		return false, nil
	}
	panic(fmt.Sprintf("unclassified origin plan %T", self))
}

// Read whether a suspend was accepted and, if not, which `repositories` have
// an `origin` remote, in one command. `None` means it was accepted.
func readAcceptedAndOrigins(backend *core.TargetsTargetLocator, sessionID string, root string, repositories []string, executor core.CommandExecutor) ([]bool, bool, error) {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).ReadSuspendOrigins(executor, sessionID, root, repositories)
}

// Whether this suspend captures OriginDelta. An accepted suspend keeps
// the capture it started with, even after its worker has exited. A new
// one applies to any managed checkout (local bare, SSH bare, or container
// workspace) with an `origin` remote or local source repository to delta
// against; if the running worker predates `suspend-worker.json`, suspend
// upgrades it in place instead of falling back to version-2 capture.
// Rust: `OriginDeltaSuspend::applies`.
func originDeltaSuspendApplies(controller *Controller, sessionID string, executor core.CommandExecutor) (bool, error) {
	backend, root, err := controller.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return false, err
	}
	// The checkout lookup can fail; an accepted suspend still applies.
	plan, planErr := originPlanForSession(controller, sessionID, &backend)
	if backend.Kind == core.TargetsTargetLocatorLocalBare && backend.HostOS() != core.SshHostOsWindows {
		_, accepted, err := readWire[core.AcceptedSuspend](&backend, sessionID, root, core.WorkerSuspendAccepted, executor)
		if err != nil {
			return false, err
		}
		if accepted {
			return true, nil
		}
		if planErr != nil {
			return false, planErr
		}
		git := executorGitForSession(executor, &backend, sessionID)
		var origins []bool
		for _, repository := range originPlanRepositories(plan) {
			output, err := git.Run(repository, &checkpoint.GitCommand{Arguments: core.RemoteURLArgs("origin")})
			if err != nil {
				return false, err
			}
			hasOrigin := core.SuspendHasOrigin(output.Status, output.Stdout)
			origins = append(origins, hasOrigin)
			if !hasOrigin {
				break
			}
		}
		return originPlanDecide(plan, origins)
	}
	var repositories []string
	if planErr == nil {
		repositories = slices.Clone(originPlanRepositories(plan))
	}
	origins, notAccepted, err := readAcceptedAndOrigins(&backend, sessionID, root, repositories, executor)
	if err != nil {
		return false, err
	}
	if !notAccepted {
		return true, nil
	}
	if planErr != nil {
		return false, planErr
	}
	return originPlanDecide(plan, origins)
}

// Whether the session's live worker advertises origin-delta quiescence
// capability (`suspend-worker.json` with a live PID in the target
// namespace).
func (o *originDeltaSuspend) workerCapable(executor core.CommandExecutor) (bool, error) {
	worker, present, err := readWire[core.WorkerIdentity](&o.backend, o.sessionID, o.root, core.WorkerSuspendCapability, executor)
	if err != nil {
		return false, err
	}
	if !present {
		return false, nil
	}
	return workerIdentityIsAlive(&o.backend, o.sessionID, o.root, worker, executor, true)
}

// Rust: `OriginDeltaSuspend::load`.
func originDeltaSuspendLoad(controller *Controller, sessionID string, executor core.CommandExecutor) (originDeltaSuspend, error) {
	session := controller.State.Sessions.GetShared(sessionID)
	if session == nil {
		return originDeltaSuspend{}, fmt.Errorf("unknown session %s", sessionID)
	}
	checkout, err := controller.State.Checkout(sessionID)
	if err != nil {
		return originDeltaSuspend{}, err
	}
	backend, root, err := controller.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return originDeltaSuspend{}, err
	}
	var checkoutPath string
	var attached bool
	switch checkout := checkout.(type) {
	case core.CheckoutManagedWorktree:
		checkoutPath = checkout.Worktree.WorktreeRoot
	case core.CheckoutManagedWorkspace:
		checkoutPath = targets.WorkspaceRoot(&backend, session.ContainerWorkspace, session.ID)
	case core.CheckoutAttached:
		attached = true
		checkoutPath = checkout.Path
	default:
		return originDeltaSuspend{}, errors.New("managed checkout is missing")
	}
	records, err := readWireBatch(
		&backend,
		sessionID,
		root,
		[]string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerSuspendRestart},
		"read suspend acceptance, request and restart",
		executor,
	)
	if err != nil {
		return originDeltaSuspend{}, err
	}
	if len(records) != 3 {
		return originDeltaSuspend{}, errors.New("stop record batch returned an unexpected count")
	}
	accepted, hasAccepted, err := decodeWire[core.AcceptedSuspend](root, core.WorkerSuspendAccepted, records[0])
	if err != nil {
		return originDeltaSuspend{}, err
	}
	request, hasRequest, err := decodeWire[core.SuspendRequest](root, core.WorkerSuspendRequest, records[1])
	if err != nil {
		return originDeltaSuspend{}, err
	}
	// A pre-250 controller may have left a matching restart record.
	// Workers can still update their request and receipt after this load.
	rollback, _, err := decodeWire[core.SuspendReceipt](root, core.WorkerSuspendRestart, records[2])
	if err != nil {
		return originDeltaSuspend{}, err
	}
	var restart *string
	if hasAccepted && rollback.Operation == accepted.Operation() {
		restart = rollback.Error
	}
	hasRequest = hasRequest && hasAccepted && accepted.Operation() == request.Operation
	requestRecorded := hasRequest
	var scope *core.SuspendCapture
	if hasAccepted {
		scope = accepted.Scope()
	}
	// Fail closed on any same-operation scope disagreement rather than
	// discarding REQUEST: normal execution derives REQUEST from ACCEPTED,
	// and failing closed avoids assuming whether an older worker acted on it.
	if accepted.SkipsCheckoutHolders() && !attached {
		return originDeltaSuspend{}, errors.New("accepted stop request skips checkout holders for a managed checkout")
	}
	if scope != nil {
		if !core.HostPathEqual(scope.Checkout, checkoutPath) {
			return originDeltaSuspend{}, errors.New("accepted stop request belongs to a different checkout")
		}
		if hasRequest {
			if !core.HostPathEqual(scope.Checkout, request.Checkout) {
				return originDeltaSuspend{}, errors.New("accepted stop request belongs to a different checkout")
			}
			if !scope.MatchesScope(request.Checkout, request.ChildSessions) {
				return originDeltaSuspend{}, errors.New("accepted stop request belongs to different child sessions")
			}
		}
	}
	var childSessions []string
	switch {
	case scope != nil:
		childSessions = slices.Clone(scope.ChildSessions)
	case hasRequest:
		if !core.HostPathEqual(request.Checkout, checkoutPath) {
			return originDeltaSuspend{}, errors.New("accepted stop request belongs to a different checkout")
		}
		// A stopped borrower can still have detached writers. Keep the
		// scope of the original stop after its worker has exited.
		childSessions = request.ChildSessions
	default:
		childSessions, err = store.EnvironmentQuiescenceSessionIDs(sessionID)
		if err != nil {
			return originDeltaSuspend{}, err
		}
	}
	var operation string
	if hasAccepted {
		operation = accepted.Operation()
	} else {
		operation, err = core.NewCommandID("origin-delta-suspend")
		if err != nil {
			return originDeltaSuspend{}, err
		}
	}
	return originDeltaSuspend{
		controller:           controller,
		sessionID:            sessionID,
		backend:              backend,
		root:                 root,
		checkout:             checkoutPath,
		attached:             attached,
		skipCheckoutHolders:  accepted.SkipsCheckoutHolders(),
		childSessions:        childSessions,
		restart:              restart,
		requestRecordedField: requestRecorded,
		acceptedField:        hasAccepted,
		operation:            operation,
	}, nil
}

func (o *originDeltaSuspend) accepted() bool {
	return o.acceptedField
}

func (o *originDeltaSuspend) alreadyQuiescent() bool {
	return strings.HasPrefix(o.operation, "parked-origin-delta-suspend-")
}

// A failed Suspend can leave its acceptance behind on a running session.
// Move and temporary stops must never inherit permission to skip holders.
// Replace an unstarted attached suspend, or a running suspend left behind
// after parking once the worker is gone. Give the next stop a new identity.
func (o *originDeltaSuspend) reconcileAcceptancePolicy(executor core.CommandExecutor, previous core.SessionState, owningSuspend bool) error {
	// Parking after a rollback whose cleanup failed can leave a live
	// acceptance. Recovery uses the acceptance identity to restore Parked.
	staleLive := previous == core.SessionStateParked && o.accepted() && !o.alreadyQuiescent()
	if !staleLive && (!o.skipCheckoutHolders || owningSuspend) {
		return nil
	}
	if previous == core.SessionStateClosing || (o.requestRecorded() && !staleLive) {
		return errors.New("cannot replace an in-flight stop request for an attached checkout")
	}
	mode, present, err := o.liveWorkerMode(executor)
	if err != nil {
		return err
	}
	if present && mode == core.WorkerRunModeCheckpointOnly {
		return errors.New("cannot replace a stop request for an attached checkout during checkpoint capture")
	}
	if staleLive && present {
		return errors.New("cannot replace a stop request while a worker is still running in the parked session's root")
	}
	children, err := store.EnvironmentQuiescenceSessionIDs(o.sessionID)
	if err != nil {
		return err
	}
	if err := o.clearAfterRestart(executor); err != nil {
		return err
	}
	o.childSessions = children
	o.acceptedField = false
	o.requestRecordedField = false
	o.skipCheckoutHolders = false
	o.operation = ""
	return nil
}

func loadMoveSuspend(controller *Controller, sessionID string, executor core.CommandExecutor) (originDeltaSuspend, error) {
	attempt, err := originDeltaSuspendLoad(controller, sessionID, executor)
	if err == nil && attempt.skipCheckoutHolders {
		return originDeltaSuspend{}, errors.New("Move recovery encountered a stop request that skips checkout holders")
	}
	return attempt, err
}

func (o *originDeltaSuspend) accept(executor core.CommandExecutor, parked, owningSuspend bool) error {
	prefix := "origin-delta-suspend"
	if parked {
		prefix = "parked-origin-delta-suspend"
	}
	operation, err := core.NewCommandID(prefix)
	if err != nil {
		return err
	}
	o.operation = operation
	o.restart = nil
	o.skipCheckoutHolders = o.attached && owningSuspend
	if err := writeWire(&o.backend, o.sessionID, o.root, core.WorkerSuspendAccepted, o.captureScope(), executor); err != nil {
		return err
	}
	o.requestRecordedField = false
	o.acceptedField = true
	return nil
}

func (o *originDeltaSuspend) requestRecorded() bool {
	return o.requestRecordedField
}

func (o *originDeltaSuspend) captureScope() core.SuspendCapture {
	return core.SuspendCapture{
		Operation:           o.operation,
		Checkout:            o.checkout,
		ChildSessions:       slices.Clone(o.childSessions),
		SkipCheckoutHolders: o.skipCheckoutHolders,
	}
}

func (o *originDeltaSuspend) cancellationReason() string {
	if o.alreadyQuiescent() {
		return "operation cancelled before parked capture"
	}
	return "operation was cancelled"
}

func (o *originDeltaSuspend) loadClosingCancellation() error {
	cancelled, reason, err := store.LoadClosingRollback(o.sessionID)
	if err != nil {
		return err
	}
	// A reasonless pre-250 flag keeps the matched legacy refusal.
	if cancelled && (reason != "" || o.restart == nil) {
		if reason == "" {
			reason = o.cancellationReason()
		}
		o.restart = &reason
	}
	return nil
}

// The admitted controller owns the session through settlement. Promote a
// matched legacy reason before yielding, preserving the first SQLite decision.
func (o *originDeltaSuspend) recordRollback(failure error) error {
	reason := alternateErrorText(failure)
	if o.restart != nil {
		reason = *o.restart
	}
	current := o.controller.State.Sessions.Index(o.sessionID)
	var owned bool
	var err error
	if o.move != nil && !o.move.InPlace {
		reason, owned, err = store.RecordMoveRollback(current, o.move.OperationID, reason)
		if owned && err == nil {
			o.move.Error = &reason
			if current.State != core.SessionStateClosing {
				applyCloseCheckpointStarted(o.controller.State.Sessions.IndexMut(o.sessionID), now())
			}
		}
	} else {
		reason, owned, err = store.RecordClosingRollback(current, reason)
	}
	if err != nil {
		return err
	}
	if !owned {
		return errors.New("rollback no longer owns the source session")
	}
	o.restart = &reason
	return nil
}

func (o *originDeltaSuspend) promoteRestart() error {
	if o.restart == nil {
		return nil
	}
	return o.recordRollback(errors.New(*o.restart))
}

func (o *originDeltaSuspend) clearAfterRestart(executor core.CommandExecutor) error {
	if err := removeWireFiles(&o.backend, o.sessionID, o.root, allSuspendWireFiles, executor); err != nil {
		return err
	}
	o.restart = nil
	return nil
}

func (o *originDeltaSuspend) receipt(executor core.CommandExecutor) (core.SuspendReceipt, bool, error) {
	receipt, present, err := readWire[core.SuspendReceipt](&o.backend, o.sessionID, o.root, core.WorkerSuspendReceipt, executor)
	if err != nil {
		return core.SuspendReceipt{}, false, err
	}
	if !present || receipt.Operation != o.operation {
		return core.SuspendReceipt{}, false, nil
	}
	return receipt, true, nil
}

func (o *originDeltaSuspend) requestStop(executor core.CommandExecutor) error {
	if _, present, err := o.receipt(executor); err != nil {
		return err
	} else if present {
		return nil
	}
	if deliveryErr := targets.OperationsFor(&o.backend, workerstaging.ControlWorker{}).RequestSuspendQuiescence(executor, o.sessionID, o.root, o.operation, o.checkout, o.childSessions, worker.RequestSuspend); deliveryErr != nil {
		expected := o.captureScope()
		// Delivery can fail after the worker's durable request is written.
		request, present, readback := readWire[core.SuspendRequest](&o.backend, o.sessionID, o.root, core.WorkerSuspendRequest, executor)
		switch {
		case readback == nil && present && request.MatchesCapture(&expected):
		case readback == nil:
			return deliveryErr
		default:
			return withLifecycleFailureReason(
				fmt.Errorf("could not confirm delivery of the stop request: %s: %w", alternateErrorText(readback), deliveryErr),
				sessiontypes.LifecycleFailureReasonSuspendPending,
			)
		}
	}
	o.requestRecordedField = true
	return nil
}

func (o *originDeltaSuspend) requestCutCheckedStop(ctx context.Context, admission *core.SessionAdmission, relay *controllerRelayLease, request core.RelayRequestRequestQuiesce, executor core.CommandExecutor) error {
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	outcome := o.cutCheckedStopOutcome(ctx, admission, relay, request, executor)
	if err := executor.EndResumableWork("record cut-checked quiescence outcome"); err != nil {
		return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
	}
	return outcome
}

// The body of `request_cut_checked_stop` between the resumable-work calls.
func (o *originDeltaSuspend) cutCheckedStopOutcome(ctx context.Context, admission *core.SessionAdmission, relay *controllerRelayLease, request core.RelayRequestRequestQuiesce, executor core.CommandExecutor) error {
	if executor.ShutdownInterrupted() {
		return quiescenceHandedOff()
	}
	var cleanup core.CommandExecutor = core.NewShutdownOnly(executor)
	var receiptErr error
	var receiptPresent bool
	if executor.CancellationRequested() {
		_, receiptPresent, receiptErr = o.receipt(cleanup)
	} else {
		_, receiptPresent, receiptErr = o.receipt(executor)
	}
	if receiptErr != nil {
		return receiptErr
	}
	if receiptPresent {
		return nil
	}
	if executor.ShutdownInterrupted() {
		return quiescenceHandedOff()
	}
	action := "Move"
	if request.IdleSuspend {
		action = "Operation"
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled(action + " was cancelled before requesting quiescence")
	}
	request.Operation = o.operation
	request.Checkout = o.checkout
	request.ChildSessions = slices.Clone(o.childSessions)
	watchCtx, stopWatching := context.WithCancel(ctx)
	interrupted := make(chan struct{})
	go func() {
		untilInterrupted(watchCtx, executor)
		if watchCtx.Err() == nil {
			close(interrupted)
		}
	}()
	connection := controllerRelayLeaseConnectionMut(relay)
	response, completed, callErr := sessionruntime.CallUntil(ctx, connection.Client, interrupted,
		func(ctx context.Context, client *sessionruntime.RelayClient) (core.RelayResponsePayload, error) {
			return client.Call(ctx, request)
		})
	stopWatching()
	var failure error
	switch {
	case callErr != nil:
		unchanged, deferred := quiesceRejection(callErr)
		if deferred != nil {
			return deferred
		}
		failure = unchanged
	case !completed && executor.ShutdownInterrupted():
		return quiescenceHandedOff()
	case !completed:
		failure = core.OperationCancelled(action + " was cancelled while waiting for quiescence")
	default:
		if _, accepted := response.(core.RelayResponsePayloadQuiesceAccepted); accepted {
			o.requestRecordedField = true
			return nil
		}
		failure = fmt.Errorf("unexpected cut-checked quiescence response: %+v", response)
	}
	if executor.ShutdownInterrupted() {
		return quiescenceHandedOff()
	}
	barrierClosed, handedOff := o.confirmBarrierClosedUntilShutdown(ctx, admission, relay, request.BarrierCommandID, executor)
	if handedOff {
		return quiescenceHandedOff()
	}
	if executor.ShutdownInterrupted() {
		return quiescenceHandedOff()
	}
	if executor.CancellationRequested() {
		return o.confirmCutCheckedStop(failure, barrierClosed, cleanup)
	}
	return o.confirmCutCheckedStop(failure, barrierClosed, executor)
}

// Confirm the cut barrier closed, abandoning the confirmation when daemon
// shutdown interrupts it first (handedOff). A confirmation that fails
// counts as not closed.
func (o *originDeltaSuspend) confirmBarrierClosedUntilShutdown(ctx context.Context, admission *core.SessionAdmission, relay *controllerRelayLease, barrierCommandID string, executor core.CommandExecutor) (closed bool, handedOff bool) {
	confirmCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	shutdown := make(chan struct{})
	go func() {
		untilShutdown(confirmCtx, executor)
		if confirmCtx.Err() == nil {
			close(shutdown)
			cancel()
		}
	}()
	closed, err := controllerRelayLeaseConfirmBarrierClosed(confirmCtx, relay, admission, barrierCommandID)
	select {
	case <-shutdown:
		return false, true
	default:
	}
	if err != nil {
		slog.Warn("could not confirm cut barrier closure", "session_id", o.sessionID, "close_error", err.Error())
		return false, false
	}
	return closed, false
}

func (o *originDeltaSuspend) confirmCutCheckedStop(errorArg error, barrierClosed bool, executor core.CommandExecutor) error {
	present, readback := o.stopRecordPresent(executor)
	switch {
	case readback != nil:
		return withLifecycleFailureReason(
			fmt.Errorf("could not confirm delivery of the stop request: %s: %w", alternateErrorText(readback), errorArg),
			sessiontypes.LifecycleFailureReasonSuspendPending,
		)
	case present:
		o.requestRecordedField = true
		return nil
	case barrierClosed:
		return errorArg
	}
	return withLifecycleFailureReason(
		fmt.Errorf("could not confirm cut barrier closed before rollback: %w", errorArg),
		sessiontypes.LifecycleFailureReasonSuspendPending,
	)
}

func (o *originDeltaSuspend) stopRecordPresent(executor core.CommandExecutor) (bool, error) {
	request, present, err := readWire[core.SuspendRequest](&o.backend, o.sessionID, o.root, core.WorkerSuspendRequest, executor)
	if err != nil {
		return false, err
	}
	expected := o.captureScope()
	requestMatches := false
	if present && request.Operation == o.operation {
		if !request.MatchesCapture(&expected) {
			return false, errors.New("accepted stop request belongs to a different scope")
		}
		requestMatches = true
	}
	if requestMatches {
		o.requestRecordedField = true
	}
	return requestMatches, nil
}

// Wait for the original worker to exit, or for the next progress report.
// A target in another namespace answers from one bounded remote loop
// instead of one round trip per poll.
func (o *originDeltaSuspend) pollWorker(worker core.WorkerIdentity, executor core.CommandExecutor) (workerPoll, error) {
	result, err := targets.OperationsFor(&o.backend, workerstaging.ControlWorker{}).PollSuspendWorker(executor, o.sessionID, o.root, worker)
	if err != nil {
		return nil, err
	}
	if !result.Alive {
		return workerPollExited{}, nil
	}
	return workerPollAlive{value: result.Progress}, nil
}

// Wait for the original worker to finish the accepted stop. After a
// person cancels, the wait still has to read and write the stop's
// records, so it runs on the shutdown-only view: only daemon shutdown
// interrupts those commands.
func (o *originDeltaSuspend) waitForStop(ctx context.Context, executor core.CommandExecutor) error {
	var cleanup core.CommandExecutor = core.NewShutdownOnly(executor)
	for {
		if err := executor.BeginResumableWork(); err != nil {
			return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
		}
		outcome := o.waitForStopOutcome(ctx, executor, cleanup)
		if err := executor.EndResumableWork("record suspend quiescence outcome"); err != nil {
			return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
		}
		if outcome == errRecordStopCancellation {
			if err := o.recordRollback(core.OperationCancelled("operation was cancelled")); err != nil {
				return withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
			}
			continue
		}
		if outcome != nil {
			return withLifecycleFailureReason(outcome, sessiontypes.LifecycleFailureReasonSuspendPending)
		}
		return nil
	}
}

var errRecordStopCancellation = errors.New("record suspend cancellation on readmission")

// The body of `wait_for_stop` between the resumable-work calls.
func (o *originDeltaSuspend) waitForStopOutcome(ctx context.Context, executor core.CommandExecutor, cleanup core.CommandExecutor) error {
	reader := executor
	if executor.CancellationRequested() && !executor.ShutdownInterrupted() {
		reader = cleanup
	}
	request, present, err := readWire[core.SuspendRequest](&o.backend, o.sessionID, o.root, core.WorkerSuspendRequest, reader)
	if err != nil {
		return err
	}
	if executor.ShutdownInterrupted() {
		return errors.New("wait for worker exit was handed off")
	}
	expected := o.captureScope()
	if !present || !request.MatchesCapture(&expected) {
		return errors.New("worker did not record the stop request")
	}
	worker := request.Worker

	displayedNotice := ""
	for {
		if executor.ShutdownInterrupted() {
			return errors.New("wait for worker exit was handed off")
		}
		if executor.CancellationRequested() && o.restart == nil {
			return errRecordStopCancellation
		}
		afterCancellation := o.restart != nil || executor.CancellationRequested()
		// A receipt can precede the worker's last cleanup tasks.
		var polled workerPoll
		var pollErr error
		if afterCancellation {
			polled, pollErr = o.pollWorker(worker, cleanup)
		} else {
			polled, pollErr = o.pollWorker(worker, executor)
		}
		var progress *core.SuspendProgress
		switch {
		case pollErr == nil:
			alive, isAlive := polled.(workerPollAlive)
			if !isAlive {
				return nil
			}
			progress = alive.value
		// A cancellation or handoff kills the in-flight wait. Go back to the
		// top to record the restart or report the handoff; the next poll no
		// longer uses this executor.
		case !afterCancellation && (executor.ShutdownInterrupted() || executor.CancellationRequested()):
			continue
		default:
			return pollErr
		}
		notice := o.stopNotice(progress)
		if text := notice.English(); displayedNotice != text {
			executor.NotifyNotice(notice)
			displayedNotice = text
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (o *originDeltaSuspend) stopNotice(progress *core.SuspendProgress) l10n.Message {
	notice := l10n.Msg("Waiting for the session's processes to stop")
	if o.restart != nil {
		notice = l10n.Msg("Restarting after the previous agent exits")
	}
	if progress == nil || progress.Operation != o.operation {
		return notice
	}
	if len(progress.RemainingPids) != 0 {
		notice = l10n.Msg("%s (PIDs %s)", notice, suspendPIDList(progress.RemainingPids))
	}
	var details l10n.Message
	switch {
	case progress.InstallRoot != "":
		details = l10n.Msg("Waiting for the mise installation in %s to stop.", progress.InstallRoot)
	case progress.WaitingForWriters:
		details = l10n.Msg("The worker is waiting for writes to finish.")
	}
	if len(progress.KernelWaitPids) != 0 {
		wait := l10n.Msg("Uninterruptible kernel wait on the target (PIDs %s).", suspendPIDList(progress.KernelWaitPids))
		if details.IsZero() {
			details = wait
		} else {
			details = l10n.Msg("%s %s", details, wait)
		}
	}
	if details.IsZero() {
		return notice
	}
	return l10n.Msg("%s. %s Check that the target filesystem is responding.", notice, details)
}

func suspendPIDList(pids []uint32) string {
	ids := make([]string, 0, len(pids))
	for _, pid := range pids {
		ids = append(ids, strconv.FormatUint(uint64(pid), 10))
	}
	return strings.Join(ids, ", ")
}

func (o *originDeltaSuspend) liveWorkerMode(executor core.CommandExecutor) (core.WorkerRunMode, bool, error) {
	launch, err := o.liveWorkerLaunch(executor)
	if err != nil || launch == nil {
		return 0, false, err
	}
	return launch.RunMode, true, nil
}

// The settings the live worker was started with; nil when it is dead.
func (o *originDeltaSuspend) liveWorkerLaunch(executor core.CommandExecutor) (*core.WorkerLaunchConfig, error) {
	existing, err := workerstaging.ProbeWorkerLiveness(executor, &o.backend, o.sessionID, o.root)
	if err != nil {
		return nil, err
	}
	if existing.Status != 0 {
		return nil, fmt.Errorf("cannot verify the retained worker's liveness: %s", strings.TrimSpace(core.LossyUTF8(existing.Stderr)))
	}
	switch string(existing.Stdout) {
	case "dead\n":
		return nil, nil
	case "alive\n", "starting\n":
		launch, _, err := readLaunchConfig(&o.backend, o.sessionID, o.root, executor)
		if err != nil {
			return nil, err
		}
		return &launch, nil
	}
	return nil, errors.New("unexpected retained worker liveness response")
}

func (o *originDeltaSuspend) startWorker(ctx context.Context, controller *Controller, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, runMode core.WorkerRunMode, reattachOnly bool, replaceExisting bool) func(ctx context.Context) (controllerRelayLease, error) {
	// Suspend can start a checkpoint worker and restart the harness on
	// rollback. Keep these futures out of its stack frame so it has room
	// to decode relay replies during checkpoint capture.
	return func(ctx context.Context) (controllerRelayLease, error) {
		plan, err := targets.ReconnectPlan(&o.backend, sessionID)
		if err != nil {
			return nil, err
		}
		if len(plan.Commands) == 0 {
			return nil, errors.New("reconnect plan is missing")
		}
		reconnect := plan.Commands[0]
		launch, err := controller.currentWorkerLaunchConfig(sessionID, &o.backend)
		if err != nil {
			return nil, err
		}
		launch.RunMode = runMode
		launch.SuspendCapture = nil
		// Inspecting a possible seal during rollback must not drain the
		// checkout or its borrowers. Only a new capture needs a scope.
		if runMode == core.WorkerRunModeCheckpointOnly && o.restart == nil {
			scope := o.captureScope()
			launch.SuspendCapture = &scope
		}
		restart := installedWorkerRestart{
			Backend:              &o.backend,
			WorkerRoot:           o.root,
			Reconnect:            &reconnect,
			Launch:               &launch,
			Prepared:             false,
			Messages:             &restartForCheckpoint,
			StagedAwsProfile:     nil,
			SwapAdmission:        nil,
			DiscardQueuedPrompts: nil,
		}
		// Quiescence proved the original worker exited. If a worker has since
		// booted in the requested mode, observe it through the existing launch
		// owner, including when the daemon exited before recording readiness.
		var existing *core.WorkerLaunchConfig
		if !replaceExisting {
			if err := executor.BeginResumableWork(); err != nil {
				return nil, err
			}
			var probeErr error
			if executor.ShutdownInterrupted() {
				probeErr = errors.New("retained worker probe was handed off")
			} else {
				existing, probeErr = o.liveWorkerLaunch(executor)
			}
			readmitted := executor.EndResumableWork("probe retained suspend worker")
			if readmitted != nil {
				return nil, readmitted
			}
			if executor.ShutdownInterrupted() {
				return nil, errors.New("retained worker probe was handed off")
			}
			if probeErr != nil {
				return nil, probeErr
			}
		}
		// Collect the live receipt while the wait is still resumable. Both
		// reattachment and replacement must readmit even on failure.
		settle := func(connection *sessionruntime.StandaloneSession, startErr error, label string) error {
			if startErr != nil {
				if err := executor.EndResumableWork(label); err != nil {
					return err
				}
				return startErr
			}
			var receipt *store.ParkedMoveReceipt
			owner, err := store.Require(ctx, sessionID)
			if err == nil {
				receipt, err = connection.ParkedMoveReceipt(ctx, sessionID)
			}
			if held := executor.EndResumableWork(label); held != nil {
				err = held
			}
			if err == nil {
				err = controller.settleWorkerRestart(owner, connection.Snapshot(), receipt)
			}
			if err != nil {
				connection.Close()
			}
			return err
		}
		var connection sessionruntime.StandaloneSession
		reattached := false
		if existing != nil && existing.RunMode == runMode {
			if err := executor.BeginResumableWork(); err != nil {
				return nil, err
			}
			observed, observeErr := controller.observeStartedWorker(ctx, sessionID, executor, restart)
			if err := settle(&observed, observeErr, "reattach to the retained suspend worker"); err != nil {
				return nil, err
			}
			connection = observed
			// A worker checks its scope only at launch. An unscoped worker
			// can report a seal, but cannot prove a checkout safe for capture.
			execution := connection.OperationalState().Execution
			sealed := execution == core.RelayExecutionStateClosing || execution == core.RelayExecutionStateClosed
			reattached = launch.SuspendCapture == nil || sealed ||
				(existing.SuspendCapture != nil && existing.SuspendCapture.Equal(*launch.SuspendCapture))
			if !reattached {
				connection.Close()
			}
		}
		if !reattached {
			if reattachOnly {
				return nil, errors.New("the retained worker exited, or was not started with the requested run mode and capture scope")
			}
			if err := controller.settlePendingCheckpointBoot(ctx, sessionID, executor, &o.backend, o.root, &reconnect); err != nil {
				return nil, err
			}
			swap, err := takeSuspendWorkerSwap(executor, startWorkerLabel)
			if err != nil {
				return nil, err
			}
			restart.SwapAdmission = swap
			restarted, restartErr := controller.restartWorkerWithInstalledBinary(ctx, sessionID, executor, restart)
			// The restart released the swap on every exit, and nothing
			// under it refilled the lifecycle slot. If a handoff closed the
			// gate meanwhile, the restart intent stays for the next daemon.
			if err := settle(&restarted, restartErr, "record managed clone suspend worker readiness"); err != nil {
				return nil, err
			}
			connection = restarted
		}
		return adoptRestartedCheckpointRelay(ctx, admission, sessionID, manager, connection)
	}
}

// Nested in `start_worker` in Rust.
const startWorkerLabel = "start managed clone suspend worker"
