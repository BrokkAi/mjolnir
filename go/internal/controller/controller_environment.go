// Port of mj-controller/src/controller/environment.rs.

// Physical teardown belongs to an environment, never to a session's UI row.
//
// Go has no task-local or thread-local worker owner, so every function that
// asks Rust's `worker_lifecycle::require`/`capture` (or runs under a caller's
// scope) takes a leading `ctx context.Context` that carries the permit:
// reclamationAcquire, reclamationAcquireWithLoss, removeTargets,
// executeOwnedTargetCleanup, stopBorrower, stopWorkersInEnvironments,
// retireSessionEnvironmentWithClonePrerequisite, retireOwnedEnvironment,
// retireOwnedEnvironmentWithClonePrerequisite, retireOwnedEnvironmentWithLoss,
// quiesceSessionEnvironment, removeRuntimePreservingWorkspace,
// destroySessionEnvironments, retireInactiveEnvironments,
// resumeCheckoutAvailable, classifyResumeEnvironment and
// classifyResumeEnvironmentWithEC2Lookup. A Reclamation owns its worker
// permits until Finish or release, because Go cannot drop them.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

// reclaimedWorker is one worker of a retiring environment and the backend
// its commands run against (Rust's `(EnvironmentWorker, TargetLocator)`).
type reclaimedWorker = struct {
	V0 store.EnvironmentWorker
	V1 core.TargetsTargetLocator
}

// Issued after retirement closes admission and every managed Stop completes.
// Ancestor-first child admissions prevent accepted mutations from
// racing Stop or physical removal. Fields are private: callers cannot invent proof.
//
// Go changes the permits to pointers: a permit is a handle that must not be
// copied, and the reclamation releases them (Rust drops them).
type reclamation struct {
	environment      store.EnvironmentRecord
	workers          []reclaimedWorker
	permits          []*store.WorkerPermit
	removedPlacement bool
}

// release gives up every worker permit. Rust drops them with the
// Reclamation; Release is idempotent, so Finish and a deferred release can
// both run.
func (r *reclamation) release() {
	for _, permit := range r.permits {
		permit.Release()
	}
}

// Exact worker whose managed Stop completed under retained launch permits.
type stoppedWorker struct {
	permit *store.WorkerPermit
	target *core.TargetsTargetLocator
	root   string
}

// Rust: `StoppedWorkerProof::session_id`.
func (s *stoppedWorker) SessionID() string {
	return s.permit.SessionID()
}

// Rust: `StoppedWorkerProof::target`.
func (s *stoppedWorker) Target() *core.TargetsTargetLocator {
	return s.target
}

// Rust: `StoppedWorkerProof::root`.
func (s *stoppedWorker) Root() string {
	return s.root
}

// Rust: `StoppedWorker::new`.
func newStoppedWorker(permit *store.WorkerPermit, target *core.TargetsTargetLocator, root string) stoppedWorker {
	return stoppedWorker{permit: permit, target: target, root: root}
}

func (r *reclamation) stoppedWorker(worker *store.EnvironmentWorker, target *core.TargetsTargetLocator) (stoppedWorker, error) {
	// Rust compares the worker by address and the location by value.
	covered := false
	for i := range r.workers {
		if &r.workers[i].V0 == worker && reflect.DeepEqual(&r.workers[i].V1, target) {
			covered = true
			break
		}
	}
	if !covered {
		return stoppedWorker{}, errors.New("retirement does not cover worker placement")
	}
	index := slices.IndexFunc(r.permits, func(permit *store.WorkerPermit) bool {
		return permit.SessionID() == worker.SessionID
	})
	if index < 0 {
		return stoppedWorker{}, errors.New("retirement does not hold worker permit")
	}
	root, err := core.WorkerRoot(target, worker.SessionID)
	if err != nil {
		return stoppedWorker{}, err
	}
	return newStoppedWorker(r.permits[index], target, root), nil
}

func backend(worker *store.EnvironmentWorker, config *core.Config) (core.TargetsTargetLocator, error) {
	return targets.RecordedBackendLocator(
		worker.Target,
		worker.SessionID,
		worker.TargetTemplateID,
		worker.Runtime,
		worker.MachineID,
		config,
	)
}

func workerSharesPlacement(placement *store.EnvironmentPlacement, worker *store.EnvironmentWorker) bool {
	ownerOp, workerOp := placementEc2Operation(placement.Runtime), placementEc2Operation(worker.Runtime)
	if ownerOp != "" || workerOp != "" {
		return ownerOp == workerOp
	}
	if placement.Target != nil && placement.Target.SameResource(worker.Target) {
		return true
	}
	return placement.MachineID != nil && worker.MachineID != nil && *worker.MachineID == *placement.MachineID
}

// optionalMachineIDEqual compares two optional machine ids by value.
func optionalMachineIDEqual(a, b *core.MachineID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Workers whose stops would be skipped if this environment's placement is lost.
func LossAffectedWorkers(sessionID string) ([]string, error) {
	ids := map[string]struct{}{sessionID: {}}
	session, err := store.ReadDurableSessionRecord(sessionID)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return slices.Sorted(maps.Keys(ids)), nil
	}
	environments, err := store.UnreclaimedWorkerEnvironments(sessionID)
	if err != nil {
		return nil, err
	}
	for i := range environments {
		environment := &environments[i]
		placement := &environment.Placement
		if environment.OwnerSessionID != sessionID ||
			!reflect.DeepEqual(placement.Target, session.Target) ||
			!optionalMachineIDEqual(placement.MachineID, session.MachineID) ||
			placement.TargetTemplateID != session.TargetTemplateID {
			continue
		}
		workers, err := store.EnvironmentWorkers(environment.ID)
		if err != nil {
			return nil, err
		}
		for j := range workers {
			if workerSharesPlacement(placement, &workers[j]) {
				ids[workers[j].SessionID] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(ids)), nil
}

// Rust: `Reclamation::acquire`.
func reclamationAcquire(ctx context.Context, admission *core.SessionAdmission, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor) (reclamation, error) {
	return reclamationAcquireWithLoss(ctx, admission, environment, config, executor, nil)
}

// Rust: `Reclamation::acquire_with_loss`.
func reclamationAcquireWithLoss(ctx context.Context, admission *core.SessionAdmission, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, loss *ConfirmedTargetLoss) (reclamation, error) {
	// The physical owner is always first, including environments with no
	// workers yet. All entry points share this ordering with lifecycle.
	owner, err := store.WorkerPermitAcquire(ctx, environment.OwnerSessionID, admission)
	if err != nil {
		return reclamation{}, err
	}
	permits := []*store.WorkerPermit{owner}
	// Rust drops the permits on every early return; Go releases them
	// unless the reclamation took them over.
	handedOver := false
	defer func() {
		if !handedOver {
			for _, permit := range permits {
				permit.Release()
			}
		}
	}()
	gate, _ := admission.GateAndSession()
	environment, workers, err := store.BeginEnvironmentRetirement(environment.ID)
	if err != nil {
		return reclamation{}, err
	}
	placement := &environment.Placement
	removedPlacement := loss != nil &&
		reflect.DeepEqual(placement.Target, loss.target) &&
		optionalMachineIDEqual(placement.MachineID, loss.machineID) &&
		placement.TargetTemplateID == loss.targetTemplateID
	if loss != nil && loss.ec2Operation != "" {
		removedPlacement = removedPlacement && loss.ec2Operation == placementEc2Operation(placement.Runtime)
	}
	if !removedPlacement {
		_, removedPlacement, err = placementEc2Terminated(placement.Runtime)
		if err != nil {
			return reclamation{}, err
		}
	}
	if removedPlacement {
		slog.Warn("retiring placement confirmed gone", "session_id", environment.OwnerSessionID, "target_id", placement.TargetTemplateID, "machine_id", placement.MachineID)
	}
	// Reviewers can nest under workers. Suspend/ForceDestroy acquire
	// parent then child, so retirement must take ancestors first too.
	// Keep every capability through Stop and removal; releasing one in
	// between would admit a checkpoint or a delivery into the target.
	admitted := map[string]struct{}{environment.OwnerSessionID: {}}
	for i := range workers {
		id := workers[i].SessionID
		if _, seen := admitted[id]; seen {
			continue
		}
		admitted[id] = struct{}{}
		child, err := gate.EnterForeground(ctx, id, "environment retirement", core.LifecycleOriginAutomatic, new(atomic.Bool), executor)
		if err != nil {
			return reclamation{}, err
		}
		permit, err := store.WorkerPermitAcquire(ctx, id, child)
		child.Release()
		if err != nil {
			return reclamation{}, err
		}
		permits = append(permits, permit)
	}
	retained := make([]reclaimedWorker, 0, len(workers))
	for i := range workers {
		worker := &workers[i]
		removed := removedPlacement && workerSharesPlacement(placement, worker)
		if !removed {
			_, removed, err = placementEc2Terminated(worker.Runtime)
			if err != nil {
				return reclamation{}, err
			}
		}
		if removed {
			if !removedPlacement || worker.SessionID != environment.OwnerSessionID {
				slog.Warn("retiring worker placement confirmed gone", "session_id", worker.SessionID, "target_id", worker.TargetTemplateID, "machine_id", worker.MachineID)
			}
			intent, err := store.LoadWorkerRestart(worker.SessionID)
			if err != nil {
				return reclamation{}, err
			}
			if intent != nil && intent.Target.SameResource(worker.Target) {
				if err := store.FinishWorkerRestart(ctx, worker.SessionID, intent.OperationID); err != nil {
					return reclamation{}, err
				}
			}
			continue
		}
		target, err := backend(worker, config)
		if err != nil {
			return reclamation{}, fmt.Errorf("resolve environment worker %s: %w", worker.SessionID, err)
		}
		retained = append(retained, reclaimedWorker{V0: *worker, V1: target})
	}
	var quiesced []core.TargetLocator
	for i := range retained {
		worker, target := &retained[i].V0, &retained[i].V1
		if core.IsBorrowed(target) {
			continue
		}
		plan, err := targets.StopContainerPlan(target, worker.SessionID)
		if err != nil {
			return reclamation{}, err
		}
		if plan != nil {
			if _, err := plan.Execute(executor); err != nil {
				return reclamation{}, fmt.Errorf("stop environment worker %s: %w", worker.SessionID, err)
			}
			quiesced = append(quiesced, worker.Target)
		}
	}
	// Every worker not quiesced by its engine stops concurrently.
	var stopping []int
	for i := range retained {
		worker := &retained[i].V0
		if !slices.ContainsFunc(quiesced, func(stopped core.TargetLocator) bool { return stopped.SameResource(worker.Target) }) {
			stopping = append(stopping, i)
		}
	}
	results := make([]error, len(stopping))
	var group sync.WaitGroup
	for n, i := range stopping {
		worker, target := &retained[i].V0, &retained[i].V1
		index := slices.IndexFunc(permits, func(permit *store.WorkerPermit) bool {
			return permit.SessionID() == worker.SessionID
		})
		if index < 0 {
			panic("environment worker permit disappeared")
		}
		permit := permits[index]
		group.Add(1)
		go func() {
			defer group.Done()
			defer func() {
				if payload := recover(); payload != nil {
					p := async.CapturePanic(payload)
					slog.Error("worker stop thread panicked", "session_id", worker.SessionID, "panic", p.Error(), "stack", p.Stack)
					results[n] = fmt.Errorf("worker stop thread panicked: %s", core.CommandThreadPanicMessage(payload))
				}
			}()
			results[n] = killRetiredEnvironmentWorker(permit, executor, worker, target)
		}()
	}
	group.Wait()
	var failures []error
	for n, i := range stopping {
		if results[n] != nil {
			failures = append(failures, fmt.Errorf("stop environment worker %s before removing shared files: %w", retained[i].V0.SessionID, results[n]))
		}
	}
	if len(failures) > 0 {
		return reclamation{}, joinRetirementFailures(failures)
	}
	handedOver = true
	return reclamation{
		environment:      environment,
		workers:          retained,
		permits:          permits,
		removedPlacement: removedPlacement,
	}, nil
}

// retirementFailures retains each cause while preserving the combined
// diagnostic used for parallel workers and multiple environments.
type retirementFailures struct{ causes []error }

func (e retirementFailures) Error() string {
	messages := make([]string, len(e.causes))
	for i, cause := range e.causes {
		messages[i] = cause.Error()
	}
	return strings.Join(messages, "; ")
}
func (e retirementFailures) Unwrap() []error      { return e.causes }
func joinRetirementFailures(causes []error) error { return retirementFailures{causes: causes} }

// killRetiredEnvironmentWorker is the body of one worker's stop thread.
// Retirement removes the root next, so the worker gets no TERM grace:
// nothing in it needs flushing.
func killRetiredEnvironmentWorker(permit *store.WorkerPermit, executor core.CommandExecutor, worker *store.EnvironmentWorker, target *core.TargetsTargetLocator) error {
	root, err := core.WorkerRoot(target, worker.SessionID)
	if err != nil {
		return err
	}
	if err := workerstaging.KillRetiredWorker(permit, executor, target, root); err != nil {
		if !core.IsBorrowed(target) {
			absent, absentErr := targets.CleanupTargetIsConfirmedAbsent(target, worker.SessionID, executor)
			if absentErr != nil {
				return absentErr
			}
			if absent {
				return nil
			}
		}
		return err
	}
	return nil
}

// isBareTargetLocator is the bare kinds of a backend locator.
func isBareBackendLocator(target *core.TargetsTargetLocator) bool {
	switch target.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		return true
	default:
		return false
	}
}

// Remove private child roots before their enclosing target disappears.
func (r *reclamation) removeTargets(ctx context.Context, executor core.CommandExecutor) error {
	if prepared := r.environment.Placement.PreparedDestination; prepared != nil {
		if err := destroyPreparedEnvironment(ctx, r, r.environment.OwnerSessionID, &prepared.Destination, executor); err != nil {
			return err
		}
	}
	if target := r.environment.Placement.Target; !r.removedPlacement && target != nil {
		switch target.(type) {
		case core.TargetLocatorLocalBare, core.TargetLocatorSshBare, core.TargetLocatorSshHostBare:
			index := slices.IndexFunc(r.workers, func(entry reclaimedWorker) bool {
				return entry.V0.SessionID == r.environment.OwnerSessionID && entry.V0.Target.SameResource(target)
			})
			if index < 0 {
				return errors.New("environment owner has no recorded worker placement")
			}
			backend := &r.workers[index].V1
			stored, err := store.EnvironmentReports(r.environment.ID)
			if err != nil {
				return err
			}
			reports := make([]struct {
				V0 string
				V1 string
			}, len(stored))
			for i, report := range stored {
				reports[i].V0, reports[i].V1 = report[0], report[1]
			}
			if err := cleanupOwnedReports(r, backend, r.environment.OwnerSessionID, reports, executor); err != nil {
				return err
			}
		default:
		}
	}
	for i := range r.workers {
		worker, target := &r.workers[i].V0, &r.workers[i].V1
		if worker.SessionID == r.environment.OwnerSessionID {
			continue
		}
		// Container retirement removes the child roots with it.
		if isBareBackendLocator(target) {
			stopped, err := r.stoppedWorker(worker, target)
			if err != nil {
				return err
			}
			plan, err := targets.StoppedBorrowedWorkerCleanupPlan(&stopped)
			if err != nil {
				return err
			}
			if _, err := plan.Execute(executor, workerstaging.ControlWorker{}); err != nil {
				return err
			}
		}
	}
	for i := range r.workers {
		worker, target := &r.workers[i].V0, &r.workers[i].V1
		if worker.SessionID == r.environment.OwnerSessionID {
			if err := executeOwnedTargetCleanup(ctx, r, target, worker, executor); err != nil {
				return err
			}
		}
	}
	// An environment may have a checkout before its first worker target.
	return nil
}

func (r *reclamation) recordPreparedInstance(instanceID string) error {
	return store.RecordPreparedEnvironmentInstance(r.environment.ID, instanceID)
}

// Finish ends the retirement. Rust consumes the Reclamation, so its
// permits are dropped when it returns; Go releases them here.
func (r *reclamation) Finish() error {
	defer r.release()
	if r.environment.Phase != store.EnvironmentPhaseReclaimed {
		return store.FinishEnvironmentRetirement(r.environment.ID)
	}
	return nil
}

func executeOwnedTargetCleanup(ctx context.Context, authority *reclamation, target *core.TargetsTargetLocator, worker *store.EnvironmentWorker, executor core.CommandExecutor) error {
	sessionID := worker.SessionID
	// Session caches can outlive one workspace generation during a Move.
	// Their owner decides from the durable inventory, not a caller's flag.
	environments, err := store.UnreclaimedWorkerEnvironments(authority.environment.OwnerSessionID)
	if err != nil {
		return err
	}
	shared := slices.ContainsFunc(environments, func(other store.EnvironmentRecord) bool {
		return other.ID != authority.environment.ID
	})
	stopped, err := authority.stoppedWorker(worker, target)
	if err != nil {
		return err
	}
	var plan targets.StoppedCleanupPlan[*stoppedWorker]
	if shared {
		plan, err = targets.RetireStoppedMoveTargetPlan(&stopped)
	} else {
		plan, err = targets.CloseStoppedTargetPlan(&stopped)
	}
	if err != nil {
		return err
	}
	if err := ignoreOutputs(plan.ExecuteContext(ctx, executor, workerstaging.ControlWorker{})); err != nil {
		absent, absentErr := targets.CleanupTargetIsConfirmedAbsent(target, sessionID, executor)
		if absentErr != nil {
			return absentErr
		}
		if !absent {
			return err
		}
		slog.Warn("target cleanup failed but exact absence was confirmed", "session_id", sessionID, "error", err.Error())
	}
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return err
	}
	if intent != nil && intent.Target.SameResource(worker.Target) {
		return store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
	}
	return nil
}

// ignoreOutputs keeps only the error of a plan's execution.
func ignoreOutputs(_ []core.CommandOutput, err error) error {
	return err
}

// Stop each borrowed worker and remove its private roots. Keep the lease
// inventory until the entire environment is reclaimed, including after Destroy.
func stopBorrower(ctx context.Context, sessionID string, config *core.Config, executor core.CommandExecutor) error {
	return stopBorrowerWithLoss(ctx, sessionID, config, executor, nil)
}

func stopBorrowerWithLoss(ctx context.Context, sessionID string, config *core.Config, executor core.CommandExecutor, onFailure func(environmentWorkerRemoteError) bool) error {
	environments, err := store.WorkerEnvironments(sessionID)
	if err != nil {
		return err
	}
	borrowed := make([]*store.EnvironmentRecord, 0, len(environments))
	for i := range environments {
		if environments[i].OwnerSessionID != sessionID {
			borrowed = append(borrowed, &environments[i])
		}
	}
	return stopWorkersInEnvironmentsWithLoss(ctx, sessionID, config, executor, borrowed, onFailure)
}

type environmentWorkerRemoteError struct {
	cause       error
	environment store.EnvironmentRecord
	worker      store.EnvironmentWorker
}

func (e environmentWorkerRemoteError) Error() string { return e.cause.Error() }
func (e environmentWorkerRemoteError) Unwrap() error { return e.cause }

func stopWorkersInEnvironments(ctx context.Context, sessionID string, config *core.Config, executor core.CommandExecutor, environments []*store.EnvironmentRecord) error {
	return stopWorkersInEnvironmentsWithLoss(ctx, sessionID, config, executor, environments, nil)
}

func stopWorkersInEnvironmentsWithLoss(ctx context.Context, sessionID string, config *core.Config, executor core.CommandExecutor, environments []*store.EnvironmentRecord, onFailure func(environmentWorkerRemoteError) bool) error {
	permit, err := store.Require(ctx, sessionID)
	if err != nil {
		return err
	}
	var failures []error
	handle := func(remoteErr environmentWorkerRemoteError) bool {
		if onFailure == nil || executor.CancellationRequested() {
			failures = append(failures, remoteErr)
			return false
		}
		if !onFailure(remoteErr) {
			failures = append(failures, remoteErr)
		}
		return true
	}
	for _, environment := range environments {
		if environment.Phase == store.EnvironmentPhaseReclaimed {
			continue
		}
		workers, err := store.EnvironmentWorkers(environment.ID)
		if err != nil {
			return err
		}
		for i := range workers {
			if workers[i].SessionID != sessionID {
				continue
			}
			_, terminated, err := placementEc2Terminated(workers[i].Runtime)
			if err != nil {
				return err
			}
			if terminated {
				continue
			}
			target, err := backend(&workers[i], config)
			if err != nil {
				return err
			}
			root, err := core.WorkerRoot(&target, sessionID)
			if err != nil {
				return err
			}
			if err := workerstaging.StopWorker(permit, executor, &target, root); err != nil {
				if !handle(environmentWorkerRemoteError{cause: err, environment: *environment, worker: workers[i]}) {
					return joinRetirementFailures(failures)
				}
				continue
			}
			if environment.OwnerSessionID != sessionID {
				stopped := newStoppedWorker(permit, &target, root)
				plan, err := targets.StoppedBorrowedWorkerCleanupPlan(&stopped)
				if err != nil {
					return err
				}
				if _, err := plan.Execute(executor, workerstaging.ControlWorker{}); err != nil {
					if !handle(environmentWorkerRemoteError{cause: err, environment: *environment, worker: workers[i]}) {
						return joinRetirementFailures(failures)
					}
				}
			}
		}
	}
	if len(failures) != 0 {
		return joinRetirementFailures(failures)
	}
	return nil
}

func retireSessionEnvironmentWithClonePrerequisite(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, clonePrerequisite cloneRetirementPrerequisite) error {
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return err
	}
	if environment == nil {
		return errors.New("session has no durable environment ownership")
	}
	if environment.OwnerSessionID != session.ID {
		return errors.New("borrowed workspace must be retired by its owner")
	}
	if session.Target != nil {
		if environment.Placement.Target == nil || !environment.Placement.Target.SameResource(session.Target) {
			return errors.New("session placement changed before environment cleanup")
		}
	}
	_, _, err = retireOwnedEnvironmentWithClonePrerequisite(ctx, *environment, config, executor, branch, CheckoutDispositionRemove, clonePrerequisite)
	return err
}

func retireOwnedEnvironment(ctx context.Context, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition) (string, bool, error) {
	return retireOwnedEnvironmentWithClonePrerequisite(ctx, environment, config, executor, branch, checkout, cloneRetirementPrerequisiteNone)
}

func retireOwnedEnvironmentWithClonePrerequisite(ctx context.Context, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, clonePrerequisite cloneRetirementPrerequisite) (string, bool, error) {
	return retireOwnedEnvironmentWithLoss(ctx, environment, config, executor, branch, checkout, clonePrerequisite, nil)
}

func retireOwnedEnvironmentWithLoss(ctx context.Context, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, clonePrerequisite cloneRetirementPrerequisite, loss *ConfirmedTargetLoss) (string, bool, error) {
	sessionID := environment.OwnerSessionID
	if loss == nil && !(environment.Phase == store.EnvironmentPhaseReclaimed && environment.Placement.ManagedWorktree == nil) {
		placement := environment.Placement
		recorded := &core.SessionRecord{ID: sessionID, Target: placement.Target, MachineID: placement.MachineID, TargetTemplateID: placement.TargetTemplateID, TargetRuntime: placement.Runtime}
		var err error
		loss, err = recordedPlacementLoss(recorded, config, executor)
		if err != nil {
			return "", false, err
		}
	}
	retained, keptCheckout := "", false
	owner, err := store.Require(ctx, environment.OwnerSessionID)
	if err != nil {
		return "", false, fmt.Errorf("retire_owned_environment requires its caller's worker permit: %w", err)
	}
	loss.saveEc2Termination()
	admission := owner.Admission()
	authority, err := reclamationAcquireWithLoss(ctx, &admission, environment, config, executor, loss)
	if err != nil {
		return "", false, err
	}
	defer authority.release()
	if authority.environment.Phase == store.EnvironmentPhaseReclaimed {
		if worktree := authority.environment.Placement.ManagedWorktree; !authority.removedPlacement && worktree != nil {
			if err := cleanupManagedWorktreeBranch(executor, worktree, branch); err != nil {
				return "", false, err
			}
		}
		return "", false, nil
	}
	if err := authority.removeTargets(ctx, executor); err != nil {
		return "", false, err
	}
	if worktree := authority.environment.Placement.ManagedWorktree; !authority.removedPlacement && worktree != nil {
		keep := false
		if checkout == CheckoutDispositionKeepWhenDirty {
			keep = worktree.Kind == core.ManagedCheckoutKindClone
			if !keep {
				dirty, err := managedWorktreeCheckoutIsDirty(executor, worktree)
				if err != nil {
					return "", false, err
				}
				keep = dirty
			}
		}
		if keep {
			retained, keptCheckout = worktree.WorktreeRoot, true
		} else {
			removal, err := authority.checkoutRemoval()
			if err != nil {
				return "", false, err
			}
			if branch == BranchDispositionKeep {
				err = retireManagedWorktree(&removal, executor, worktree, clonePrerequisite)
			} else {
				err = cleanupManagedWorktree(&removal, executor, worktree, branch)
			}
			if err != nil {
				return "", false, err
			}
		}
	}
	if placement := &authority.environment.Placement; !authority.removedPlacement && placement.Target != nil {
		target, err := targets.RecordedBackendLocator(
			placement.Target,
			sessionID,
			placement.TargetTemplateID,
			placement.Runtime,
			placement.MachineID,
			config,
		)
		if err != nil {
			return "", false, err
		}
		if release := buildcache.BuildStateReleaseForEnvironment(sessionID, placement, &target, config); release != nil {
			if err := releaseBuildState(executor, sessionID, placement, config, release); err != nil {
				return "", false, err
			}
		}
	}
	if err := authority.Finish(); err != nil {
		return "", false, err
	}
	return retained, keptCheckout, nil
}

// releaseBuildState releases the build state of a retired placement unless
// the session goes on running in a placement that shares its workspace root.
func releaseBuildState(executor core.CommandExecutor, sessionID string, placement *store.EnvironmentPlacement, config *core.Config, release *buildcache.BuildStateRelease) error {
	live, err := store.ReadDurableSessionRecord(sessionID)
	if err != nil {
		return err
	}
	var replacement *core.SessionRecord
	if live != nil && live.Target != nil && !live.Target.SameResource(placement.Target) {
		replacement = live
	}
	var replacementBackend *core.TargetsTargetLocator
	if replacement != nil {
		target, err := targets.BackendLocator(replacement.Target, replacement, config)
		if err != nil {
			slog.Warn("replacement placement could not be resolved; retaining build state", "session_id", sessionID, "error", err.Error())
		} else {
			replacementBackend = &target
		}
	}
	if replacement == nil || replacementBackend != nil {
		var liveSession *core.SessionRecord
		if replacementBackend != nil {
			liveSession = replacement
		}
		if remaining := release.Excluding(liveSession, replacementBackend); remaining != nil {
			remaining.Run(executor)
		}
	}
	return nil
}

// Suspend can move large Podman storage cleanup to its existing supervised
// task. Admission is closed and managed Stops complete before it returns.
func quiesceSessionEnvironment(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return err
	}
	if environment == nil {
		return errors.New("session has no environment")
	}
	owner, err := store.Require(ctx, environment.OwnerSessionID)
	if err != nil {
		return fmt.Errorf("quiesce_session_environment requires its caller's worker permit: %w", err)
	}
	admission := owner.Admission()
	authority, err := reclamationAcquire(ctx, &admission, *environment, config, executor)
	if err != nil {
		return err
	}
	defer authority.release()
	if worktree := authority.environment.Placement.ManagedWorktree; worktree != nil {
		removal, err := authority.checkoutRemoval()
		if err != nil {
			return err
		}
		return cleanupManagedWorktree(&removal, executor, worktree, BranchDispositionKeep)
	}
	return nil
}

// A deletion capability is scoped to one exact checkout and to the lifetime
// of the retirement holding all worker launch permits, or to a just-created checkout
// which has never been handed to a worker.
type checkoutRemoval struct {
	checkout   *core.ManagedWorktree
	retirement *reclamation
}

func (c *checkoutRemoval) Covers(checkout *core.ManagedWorktree) error {
	if !reflect.DeepEqual(c.checkout, checkout) {
		return errors.New("checkout deletion capability does not cover this checkout")
	}
	return nil
}

func (r *reclamation) checkoutRemoval() (checkoutRemoval, error) {
	if r.environment.Phase != store.EnvironmentPhaseRetiring {
		return checkoutRemoval{}, errors.New("environment no longer owns checkout retirement")
	}
	if r.environment.Placement.ManagedWorktree == nil {
		return checkoutRemoval{}, errors.New("environment owns no checkout")
	}
	return checkoutRemoval{
		checkout:   r.environment.Placement.ManagedWorktree,
		retirement: r,
	}, nil
}

// Replace execution while retaining the owned workspace and its identity.
// Failed removal leaves admission closed; successful removal retires the old
// leases before reopening, under the same owner permit used by reclamation.
func removeRuntimePreservingWorkspace(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return err
	}
	if environment == nil {
		return errors.New("session has no environment")
	}
	if environment.Phase == store.EnvironmentPhaseReclaimed {
		return nil
	}
	if !reflect.DeepEqual(environment.Placement.Target, session.Target) {
		return errors.New("runtime placement changed before replacement")
	}
	owner, err := store.Require(ctx, environment.OwnerSessionID)
	if err != nil {
		return fmt.Errorf("remove_runtime_preserving_workspace requires its caller's worker permit: %w", err)
	}
	admission := owner.Admission()
	authority, err := reclamationAcquire(ctx, &admission, *environment, config, executor)
	if err != nil {
		return err
	}
	defer authority.release()
	if err := authority.removeTargets(ctx, executor); err != nil {
		return err
	}
	if authority.environment.Placement.ManagedWorktree == nil && authority.environment.Placement.ProjectDirectory == nil {
		// This target owned the workspace which removal just reclaimed. A
		// later restoration creates a fresh environment instead of reopening it.
		return authority.Finish()
	}
	return store.FinishEnvironmentRuntimeRemoval(authority.environment.ID)
}

// Destroy relinquishes every environment the logical owner left behind,
// including an interrupted Move. Failure of one never hides the others.
func destroySessionEnvironments(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition) error {
	environments, err := store.WorkerEnvironments(session.ID)
	if err != nil {
		return err
	}
	var failures []error
	for _, environment := range environments {
		if environment.OwnerSessionID != session.ID {
			continue
		}
		if _, _, err := retireOwnedEnvironment(ctx, environment, config, executor, branch, CheckoutDispositionRemove); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return joinRetirementFailures(failures)
	}
	return nil
}

// Automatic permanent deletion must settle every old placement too; a failed
// stop retains the logical record and all outstanding physical ownership.
func retireInactiveEnvironments(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	retained, kept := "", false
	environments, err := store.WorkerEnvironments(session.ID)
	if err != nil {
		return "", false, err
	}
	var failures []error
	for _, environment := range environments {
		if environment.OwnerSessionID != session.ID {
			continue
		}
		path, ok, err := retireOwnedEnvironmentWithLoss(ctx, environment, config, executor, branch, checkout, cloneRetirementPrerequisiteNone, loss)
		if err != nil {
			failures = append(failures, err)
		} else if ok {
			retained, kept = path, true
		}
	}
	if len(failures) > 0 {
		return "", false, joinRetirementFailures(failures)
	}
	return retained, kept, nil
}

// sshTargetEc2Terminated reports whether ssh reached an EC2 instance that is
// confirmed terminated. Housekeeping rows keep only this SSH destination, whose
// own key names the instance's operation. Nothing else proves that a host is
// gone: one that left the configuration can still be running.
func sshTargetEc2Terminated(ssh *core.SshTarget) (bool, error) {
	identity, _ := core.SSHMachineIdentity(ssh)
	operation, _ := core.Ec2IdentityOperation(identity, core.Ec2RecordsDir())
	return store.IsEc2OperationTerminated(operation)
}

func TargetAvailability(controller *Controller, sessionID string, executor core.CommandExecutor) (targets.TargetAvailability, error) {
	return targetAvailabilityWithStart(controller, sessionID, executor, true)
}

func targetAvailabilityWithStart(controller *Controller, sessionID string, executor core.CommandExecutor, start bool) (targets.TargetAvailability, error) {
	record := controller.State.Sessions.GetShared(sessionID)
	if record == nil {
		return 0, fmt.Errorf("unknown session %s", sessionID)
	}
	return targetAvailabilityForRecord(controller, record, executor, start)
}

func targetAvailabilityForRecord(controller *Controller, record *core.SessionRecord, executor core.CommandExecutor, start bool) (targets.TargetAvailability, error) {
	sessionID := record.ID
	if record.Target == nil {
		return targets.TargetAvailabilityMissing, nil
	}
	locator, err := targets.BackendLocator(record.Target, record, &controller.Config)
	if err != nil {
		return 0, err
	}
	plan, err := targets.TargetRecoveryPlan(&locator, sessionID)
	if err != nil {
		return 0, err
	}
	if plan != nil {
		output, err := executor.Execute(&plan.Exists)
		if err != nil {
			return 0, fmt.Errorf("check retained target before Restart: %w", err)
		}
		switch {
		case output.Status == 0 && !start:
			return targets.TargetAvailabilityReachable, nil
		case output.Status == 0:
			outcome, err := targets.EnsureRecoveryTargetRunning(executor, plan)
			if errors.Is(err, targets.ErrContainerRemovalInterrupted) {
				return targets.TargetAvailabilityMissing, nil
			}
			if err != nil {
				return 0, err
			}
			if outcome == core.TargetRecoveryOutcomeMissing {
				return targets.TargetAvailabilityMissing, nil
			}
			return targets.TargetAvailabilityReachable, nil
		case output.Status == 1, output.Status == core.ContainerExistsRemovalInterrupted:
			// Podman cannot start or inspect a container whose removal was
			// interrupted, so only what is stored outside it can be reused.
			return targets.TargetAvailabilityMissing, nil
		case output.Status == 125:
			return targets.TargetAvailabilityUnreachable, nil
		case output.Status == 255 && locatorIsRemote(&locator):
			return targets.TargetAvailabilityUnreachable, nil
		default:
			return 0, fmt.Errorf("could not confirm retained target availability before Restart (status %d): %s",
				output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
	}
	if endpoint, ok := locator.ContainerEndpoint(); ok && endpoint.Engine == "container" {
		return targets.AppleContainerAvailability(endpoint, executor, start)
	}
	probe, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&locator,
		sessionID,
		[]string{"true"},
		"probe retained target before Restart",
	)
	if err != nil {
		return 0, err
	}
	output, err := executor.Execute(&probe)
	if err != nil {
		return 0, fmt.Errorf("probe retained target before Restart: %w", err)
	}
	switch {
	case output.Status == 0:
		return targets.TargetAvailabilityReachable, nil
	case output.Status == 255 && locatorIsRemote(&locator):
		return targets.TargetAvailabilityUnreachable, nil
	default:
		return 0, fmt.Errorf("could not confirm retained target availability before Restart (status %d); refusing destructive fallback: %s",
			output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
}

func locatorIsRemote(locator *core.TargetsTargetLocator) bool {
	switch locator.Kind {
	case core.TargetsTargetLocatorAwsEc2,
		core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare,
		core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
		return true
	default:
		return false
	}
}

// Directory evidence shared by advisory preflight and the lifecycle decision.
func directoryAvailable(backend *core.TargetsTargetLocator, directory string, executor core.CommandExecutor) (bool, error) {
	if _, windows := targets.WindowsTargetOf(backend); windows {
		return targets.OperationsFor(backend, workerstaging.ControlWorker{}).WindowsDirectoryExists(executor, directory)
	}
	command := workerstaging.DirectoryPresenceCommand(backend, directory)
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
	default:
		return false, fmt.Errorf("unexpected directory presence response %s", core.RustDebugString(value))
	}
}

func retainedContainerCheckoutAvailable(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	exists, err := targets.RetainedWorkspaceVolumeExists(backend, sessionID, executor)
	if err != nil {
		return false, err
	}
	if exists {
		return true, nil
	}
	record := controller.State.Sessions.Index(sessionID)
	workspace := targets.WorkspaceRoot(backend, record.ContainerWorkspace, sessionID)
	checkouts, err := resumeCheckoutDirectories(controller, sessionID, backend)
	if err != nil {
		return false, err
	}
	paths := map[string]struct{}{}
	if backend.Kind == core.TargetsTargetLocatorLocalPodman || backend.Kind == core.TargetsTargetLocatorSshPodman {
		if backend.WorkspaceStorage.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorHostPath {
			paths[backend.WorkspaceStorage.Path] = struct{}{}
		}
	}
	// Only a directory the environment attached can hold its checkout. A Nitro
	// sandbox attaches none, though its record keeps saved ones for a later
	// Move (#3226).
	for _, mount := range record.AttachedDirectories(&controller.Config) {
		for _, directory := range append(slices.Clone(checkouts), workspace) {
			if relative, ok := core.PathStripPrefix(directory, mount.Destination); ok {
				paths[core.Join(mount.Source, relative)] = struct{}{}
			}
		}
		if core.PathStartsWith(mount.Destination, workspace) {
			paths[mount.Source] = struct{}{}
		}
	}
	var host core.TargetsTargetLocator
	switch backend.Kind {
	case core.TargetsTargetLocatorSshHostBare,
		core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
		host = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: backend.SSH}
	default:
		host = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	}
	present := false
	var unknown error
	// The set orders its paths component by component, as a BTreeSet<PathBuf>.
	ordered := slices.SortedFunc(maps.Keys(paths), core.ComparePaths)
	for _, path := range ordered {
		found, err := directoryAvailable(&host, path, executor)
		if err != nil {
			unknown = err
			continue
		}
		present = present || found
	}
	if present {
		return true, nil
	}
	if unknown != nil {
		return false, unknown
	}
	return false, nil
}

func resumeCheckoutAvailable(ctx context.Context, controller *Controller, sessionID string, executor core.CommandExecutor) (bool, error) {
	backend, root, err := controller.workerPlacement(ctx, sessionID)
	if err != nil {
		return false, err
	}
	availability, err := targetAvailabilityWithStart(controller, sessionID, executor, false)
	if err != nil {
		return false, err
	}
	switch availability {
	case targets.TargetAvailabilityUnreachable:
		return false, errors.New("target engine is unreachable")
	case targets.TargetAvailabilityMissing:
		return retainedContainerCheckoutAvailable(controller, sessionID, &backend, executor)
	case targets.TargetAvailabilityReachable:
	}
	return checkoutAvailableOnReachableTarget(controller, sessionID, &backend, root, executor)
}

func checkoutAvailableOnReachableTarget(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor) (bool, error) {
	checkout, err := probeResumeCheckout(controller, sessionID, backend, root, executor)
	return checkout.present, err
}

type resumeCheckoutEvidence struct {
	present  bool
	recovery string
}

func probeResumeCheckout(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor) (resumeCheckoutEvidence, error) {
	var checkout resumeCheckoutEvidence
	command := workerstaging.WorkerRecoveryCommand(backend, root)
	output, err := executor.Execute(&command)
	if err != nil {
		return checkout, err
	}
	if output.Status != 0 {
		if len(output.Stderr) != 0 {
			return checkout, fmt.Errorf("cannot inspect retained parent runtime: %s", core.LossyUTF8(output.Stderr))
		}
		return checkout, errors.New("cannot inspect pending checkout recovery")
	}
	checkout.recovery = strings.TrimSpace(core.LossyUTF8(output.Stdout))
	// An interrupted repair needs Git recovery even if its path is unreadable.
	if checkout.recovery == "checkout-partial" {
		return checkout, nil
	}
	checkout.present, err = resumeCheckoutsPresent(controller, sessionID, backend, executor)
	return checkout, err
}

func resumeCheckoutDirectories(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) ([]string, error) {
	checkout, err := controller.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	if _, managed := checkout.Effective().(core.CheckoutManagedWorkspace); managed {
		record := controller.State.Sessions.Index(sessionID)
		if bundle := record.ProjectBundle(&controller.Config); bundle != nil {
			workspace := targets.WorkspaceRoot(backend, record.ContainerWorkspace, sessionID)
			directories := make([]string, 0, len(bundle.Repositories))
			for _, repository := range bundle.Repositories {
				directories = append(directories, core.Join(workspace, repository.Destination))
			}
			return directories, nil
		}
	}
	directory, err := resumeCheckoutDirectory(controller, sessionID, backend)
	if err != nil {
		return nil, err
	}
	return []string{directory}, nil
}

func resumeCheckoutsPresent(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	present := true
	directories, err := resumeCheckoutDirectories(controller, sessionID, backend)
	if err != nil {
		return false, err
	}
	for _, directory := range directories {
		available, err := directoryAvailable(backend, directory, executor)
		if err != nil {
			return false, err
		}
		present = present && available
	}
	return present, nil
}

func resumeCheckoutDirectory(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (string, error) {
	session := controller.State.Sessions.Index(sessionID)
	checkout, err := controller.State.Checkout(sessionID)
	if err != nil {
		return "", err
	}
	if path, ok := checkout.ProjectDirectory(); ok {
		return path, nil
	}
	root := targets.WorkspaceRoot(backend, session.ContainerWorkspace, sessionID)
	if bundle := session.ProjectBundle(&controller.Config); bundle != nil {
		if primary := bundle.Primary(); primary != nil {
			return core.Join(root, primary.Destination), nil
		}
	}
	return root, nil
}

// Evidence for Resume, obtained while its worker lifecycle permit is held.
//
//sumtype:decl
type resumeEnvironment interface{ isResumeEnvironment() }

type resumeEnvironmentLiveWorker struct{}

type resumeEnvironmentWorkerMissing struct{}

type resumeEnvironmentParentDataMissing struct{}

type resumeEnvironmentRetainedContainerMissing struct{}

type resumeEnvironmentCheckoutMissing struct{}

type resumeEnvironmentAbsent struct{}

type resumeEnvironmentUnknown struct {
	value error
}

func (resumeEnvironmentLiveWorker) isResumeEnvironment()               {}
func (resumeEnvironmentWorkerMissing) isResumeEnvironment()            {}
func (resumeEnvironmentParentDataMissing) isResumeEnvironment()        {}
func (resumeEnvironmentRetainedContainerMissing) isResumeEnvironment() {}
func (resumeEnvironmentCheckoutMissing) isResumeEnvironment()          {}
func (resumeEnvironmentAbsent) isResumeEnvironment()                   {}
func (resumeEnvironmentUnknown) isResumeEnvironment()                  {}

// Evidence about one recorded placement, bound to its configured EC2 identity.
//
// machine and template are Rust's `Option<Machine>` and
// `Option<TargetTemplate>`: nil is None.
type ConfirmedTargetLoss struct {
	target           core.TargetLocator
	machineID        *core.MachineID
	targetTemplateID string
	ec2Operation     string
	ec2              *core.Ec2InstanceRef
	machine          core.Machine
	template         core.TargetTemplate
}

// The stopped raw checkout outlives its worker placement. Its reclaimed
// environment is the durable owner of the host identity after target is cleared.
func lossPlacement(session *core.SessionRecord) (core.TargetLocator, *core.MachineID, bool, error) {
	if session.Target != nil {
		return session.Target, session.MachineID, true, nil
	}
	if session.State != core.SessionStateStopped ||
		session.ProjectDirectory == nil ||
		session.ManagedWorktree != nil {
		return nil, nil, false, nil
	}
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return nil, nil, false, err
	}
	if environment == nil {
		return nil, nil, false, nil
	}
	if environment.OwnerSessionID != session.ID ||
		!optionalStringEqual(environment.Placement.ProjectDirectory, session.ProjectDirectory) ||
		environment.Placement.TargetTemplateID != session.TargetTemplateID ||
		(session.MachineID != nil && !optionalMachineIDEqual(environment.Placement.MachineID, session.MachineID)) {
		return nil, nil, false, nil
	}
	if environment.Placement.Target == nil {
		return nil, nil, false, nil
	}
	return environment.Placement.Target, environment.Placement.MachineID, true, nil
}

// EffectiveSessionTargetRuntime returns the session's recorded runtime, or for
// legacy borrowers without one, the environment placement runtime when the
// borrower still shares that exact resource.
func EffectiveSessionTargetRuntime(session *core.SessionRecord) (*core.TargetRuntimeSettings, error) {
	if session == nil || session.Target == nil {
		return nil, nil
	}
	if session.TargetRuntime != nil {
		return session.TargetRuntime, nil
	}
	env, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return nil, err
	}
	return store.Ec2FenceRuntime(session, env), nil
}

func recordedSSHIdentity(session *core.SessionRecord) (string, bool) {
	if session == nil {
		return "", false
	}
	return runtimeSSHIdentity(session.TargetRuntime)
}

func placementEc2Operation(runtime *core.TargetRuntimeSettings) string {
	if runtime != nil {
		if ssh, ok := runtime.Connection.(core.TargetConnectionSsh); ok {
			op, _ := core.Ec2OperationOf(ssh.SSH)
			return op
		}
	}
	return ""
}

func placementEc2Terminated(runtime *core.TargetRuntimeSettings) (store.Ec2TerminatedOperationRecord, bool, error) {
	return store.LoadEc2TerminatedOperation(placementEc2Operation(runtime))
}

// SessionConfirmedTerminatedEc2 reports whether session's recorded EC2 host
// (or, for legacy borrowers without a recorded runtime, its matching
// environment placement) is confirmed terminated in SQLite.
func SessionConfirmedTerminatedEc2(session *core.SessionRecord) (bool, error) {
	runtime, err := EffectiveSessionTargetRuntime(session)
	if err != nil {
		return false, err
	}
	_, terminated, err := placementEc2Terminated(runtime)
	return terminated, err
}

// ConfirmedTargetMissing reports whether the managed target of a session is
// confirmed gone, read without starting, entering, changing or locking it:
// its EC2 host is recorded terminated, or the container engine answered that
// no container exists for it (or one whose removal was interrupted). An
// unreachable host or engine is an error, never a missing target. A bare
// placement has nothing that can prove its loss, and a borrowed container
// belongs to the session that owns it, whose own lifecycle can remove and
// recreate it.
func (c *Controller) ConfirmedTargetMissing(ctx context.Context, sessionID string, executor core.CommandExecutor) (bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.Target == nil {
		return false, nil
	}
	terminated, err := SessionConfirmedTerminatedEc2(session)
	if err != nil || terminated {
		return terminated, err
	}
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil || core.IsBorrowed(&backend) {
		return false, err
	}
	if container, err := targets.ParkedContainerOf(&backend, sessionID); err != nil || container == nil {
		return false, err
	}
	// Only the engine's existence answer: no inspection, and none of the
	// recovery lock a Resume of the same container takes.
	availability, err := targetAvailabilityForRecord(c, session, executor, false)
	return err == nil && availability == targets.TargetAvailabilityMissing, err
}

func runtimeSSHIdentity(runtime *core.TargetRuntimeSettings) (string, bool) {
	if runtime == nil {
		return "", false
	}
	connection, ok := runtime.Connection.(core.TargetConnectionSsh)
	if !ok || connection.SSH.IdentityFile == nil || *connection.SSH.IdentityFile == "" {
		return "", false
	}
	return *connection.SSH.IdentityFile, true
}

// RecordedEc2HostForSession resolves the identity captured with the session,
// without following the current machine configuration.
func RecordedEc2HostForSession(session *core.SessionRecord, recordsRoot string) (core.Ec2InstanceRef, bool) {
	identity, ok := recordedSSHIdentity(session)
	if !ok {
		return core.Ec2InstanceRef{}, false
	}
	return core.LookupEc2HostForIdentity(identity, recordsRoot)
}

// recordedEc2HostForSessionChecked is RecordedEc2HostForSession for a
// decision that names the record as evidence: a record that is absent or
// inactive is not found, and one that cannot be read or decoded is an error,
// since it may still prove the instance exists.
func recordedEc2HostForSessionChecked(session *core.SessionRecord) (core.Ec2InstanceRef, bool, error) {
	identity, ok := recordedSSHIdentity(session)
	if !ok {
		return core.Ec2InstanceRef{}, false, nil
	}
	return ec2RecordEvidence(core.LookupEc2HostForIdentityChecked(identity, core.Ec2RecordsDir()))
}

// ec2RecordEvidence reads a checked EC2 record lookup as evidence: a record
// that is absent or inactive is not found, and any other failure is an error.
func ec2RecordEvidence(instance core.Ec2InstanceRef, found bool, err error) (core.Ec2InstanceRef, bool, error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, core.ErrEc2RecordInactive) {
		return core.Ec2InstanceRef{}, false, nil
	}
	return instance, found, err
}

func (c *ConfirmedTargetLoss) StillMatches(session *core.SessionRecord, config *core.Config) bool {
	target, machine, ok, err := lossPlacement(session)
	if err != nil || !ok ||
		!reflect.DeepEqual(target, c.target) ||
		!optionalMachineIDEqual(machine, c.machineID) ||
		session.TargetTemplateID != c.targetTemplateID {
		return false
	}
	effective := *session
	if effective.TargetRuntime == nil {
		runtime, err := EffectiveSessionTargetRuntime(session)
		if err != nil {
			return false
		}
		effective.TargetRuntime = runtime
	}
	if c.ec2Operation != "" {
		if placementEc2Operation(effective.TargetRuntime) != c.ec2Operation {
			return false
		}
		if terminated, err := store.IsEc2OperationTerminated(c.ec2Operation); err == nil && terminated {
			return true
		}
		if c.ec2 == nil {
			return false
		}
	}
	if c.ec2 == nil {
		return core.PlacementNoLongerConfigured(c.target, c.machineID, effective.TargetRuntime, config)
	}
	var configuredMachine core.Machine
	if c.machineID != nil {
		configuredMachine = config.Machines[*c.machineID]
	}
	if !reflect.DeepEqual(c.machine, configuredMachine) ||
		!reflect.DeepEqual(c.template, config.Targets[c.targetTemplateID]) {
		return false
	}
	if _, recorded := recordedSSHIdentity(&effective); recorded {
		current, found := RecordedEc2HostForSession(&effective, core.Ec2RecordsDir())
		return found && reflect.DeepEqual(current, *c.ec2)
	}
	backend, err := targets.BackendLocator(c.target, session, config)
	if err != nil {
		return false
	}
	current, found := core.LookupEc2HostForLocator(&backend)
	return found && reflect.DeepEqual(current, *c.ec2)
}

// CommitConfirmedTargetLoss serializes loss while holding the same configuration
// lock used by host edits. Classification never writes; this is where a
// confirmed EC2 termination is persisted, once the loss still matches.
func CommitConfirmedTargetLoss(session *core.SessionRecord, loss *ConfirmedTargetLoss) (core.SessionState, error) {
	config, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return "", err
	}
	defer guard.Close() //nolint:errcheck // config lock: closing releases the lock; nothing is written
	current, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil {
		return "", err
	}
	if current == nil {
		return "", errors.New("session disappeared during target classification")
	}
	if !loss.StillMatches(current, &config) {
		return "", errors.New("Session target changed during classification; run the command again")
	}
	// The host's death was confirmed independently of the session's state, so
	// it is kept even when the session is already Stopped or the CAS below loses.
	loss.saveEc2Termination()
	if current.State == core.SessionStateStopped {
		if current.UpdatedAt != session.UpdatedAt {
			return "", errors.New("Session changed during target classification; run the command again")
		}
		return current.State, nil
	}
	kind := core.SessionFailureHostRemoved
	if loss.ec2 != nil || loss.ec2Operation != "" {
		kind = core.SessionFailureTargetMissing
	}
	state, ok, err := store.MarkResumeTargetMissingIfCurrent(
		session,
		"Session target is confirmed gone",
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		kind,
	)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("Session changed during target classification; run the command again")
	}
	return state, nil
}

// Build removal evidence while the caller holds configuration and lifecycle admission.
func RemovedPlacementLoss(session *core.SessionRecord, config *core.Config) (ConfirmedTargetLoss, bool) {
	if !core.PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, config) {
		return ConfirmedTargetLoss{}, false
	}
	if session.Target == nil {
		return ConfirmedTargetLoss{}, false
	}
	return ConfirmedTargetLoss{
		target:           session.Target,
		machineID:        session.MachineID,
		targetTemplateID: session.TargetTemplateID,
		ec2:              nil,
		machine:          nil,
		template:         config.Targets[session.TargetTemplateID],
	}, true
}

//sumtype:decl
type TargetLossClassification interface{ isTargetLossClassification() }

type TargetLossClassificationReachable struct{}

type TargetLossClassificationMissing struct{}

type TargetLossClassificationLost struct {
	Value *ConfirmedTargetLoss
}

func (TargetLossClassificationReachable) isTargetLossClassification() {}
func (TargetLossClassificationMissing) isTargetLossClassification()   {}
func (TargetLossClassificationLost) isTargetLossClassification()      {}

// recordedPlacementLoss never refreshes an SSH identity when deciding whether
// the recorded placement is gone. It only reads: a confirmed EC2 termination
// is noted on the loss, and the lifecycle operation that acts on the loss
// persists it.
func recordedPlacementLoss(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (*ConfirmedTargetLoss, error) {
	identity, recorded := recordedSSHIdentity(session)
	if !recorded {
		return nil, nil
	}
	var machine core.Machine
	if session.MachineID != nil {
		machine = config.Machines[*session.MachineID]
	}
	template := config.Targets[session.TargetTemplateID]
	evidence := &ConfirmedTargetLoss{target: session.Target, machineID: session.MachineID, targetTemplateID: session.TargetTemplateID, machine: machine, template: template}
	term, terminated, err := placementEc2Terminated(session.TargetRuntime)
	if err != nil {
		return nil, err
	}
	if terminated {
		evidence.ec2Operation = term.Operation
		return evidence, nil
	}
	recOp := placementEc2Operation(session.TargetRuntime)
	sameConfiguredHost := func(conn core.SshConnection) bool {
		return conn.IdentityFile != nil && core.HostPathEqual(identity, *conn.IdentityFile)
	}
	configured, ssh := machine.(core.MachineSsh)
	if !ssh {
		if recOp == "" || template == nil {
			return nil, nil
		}
		templateSSH := template.SSHConnection()
		if templateSSH == nil || sameConfiguredHost(*templateSSH) {
			return nil, nil
		}
		_, found, err := recordedEc2HostForSessionChecked(session)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, unprovableEc2Loss(session.ID)
		}
		return nil, nil
	}
	if sameConfiguredHost(configured.SSH) {
		return nil, nil
	}
	instance, found, err := recordedEc2HostForSessionChecked(session)
	if err != nil {
		return nil, err
	}
	if !found {
		if recOp != "" {
			return nil, unprovableEc2Loss(session.ID)
		}
		return nil, nil
	}
	gone, err := ec2InstanceGone(context.Background(), &instance, executor)
	if err != nil {
		return nil, err
	}
	if !gone {
		return nil, core.RefusalPreconditionf("The recorded EC2 instance is not terminated. Restore access to it, or terminate it")
	}
	evidence.noteEc2Loss(session, &instance)
	return evidence, nil
}

// unprovableEc2Loss is the refusal for a placement whose SSH identity no
// longer matches the configured host while nothing proves its EC2 instance
// is gone.
func unprovableEc2Loss(sessionID string) error {
	return core.RefusalPreconditionf("The recorded SSH identity differs from the configured host, and its EC2 record cannot prove termination. Run `mj destroy --session %s` to remove a stuck session.", sessionID).Final()
}

// noteEc2Loss records on c the EC2 instance whose termination the caller
// confirmed with a read-only AWS query. It writes nothing: the lifecycle
// operation that acts on the loss persists it with saveEc2Termination.
func (c *ConfirmedTargetLoss) noteEc2Loss(session *core.SessionRecord, instance *core.Ec2InstanceRef) {
	c.ec2 = instance
	c.ec2Operation = placementEc2Operation(session.TargetRuntime)
}

// saveEc2Termination persists the termination noted by noteEc2Loss. Only a
// lifecycle owner that acts on the loss calls it; a preview never does. A
// failed save is a warning because the loss is still acted on, and a later
// classification confirms the termination again.
func (c *ConfirmedTargetLoss) saveEc2Termination() {
	if c == nil || c.ec2 == nil || c.ec2Operation == "" {
		return
	}
	target := c.targetTemplateID
	if c.machineID != nil {
		target = c.machineID.String()
	}
	if err := store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: c.ec2Operation, InstanceID: c.ec2.InstanceID, Region: c.ec2.Region, Account: aws.ToString(c.ec2.Account), TargetName: target}); err != nil {
		slog.Warn("could not save confirmed EC2 termination", "operation", c.ec2Operation, "error", err)
	}
}

// Classify loss only for an explicit user operation; network failure alone is unknown.
// Classification never writes, so a preview may call it. The caller that acts
// on a lost classification persists a confirmed EC2 termination
// (CommitConfirmedTargetLoss, retireOwnedEnvironmentWithLoss).
func ClassifyTargetLoss(controller *Controller, sessionID string, executor core.CommandExecutor) (TargetLossClassification, error) {
	session := controller.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("unknown session")
	}
	target, machineID, ok, err := lossPlacement(session)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("session has no recorded target")
	}
	effective := *session
	effective.Target = target
	effective.MachineID = machineID
	if effective.TargetRuntime == nil {
		runtime, err := EffectiveSessionTargetRuntime(&effective)
		if err != nil {
			return nil, err
		}
		effective.TargetRuntime = runtime
	}
	var machine core.Machine
	if effective.MachineID != nil {
		machine = controller.Config.Machines[*effective.MachineID]
	}
	evidence := ConfirmedTargetLoss{
		target:           target,
		machineID:        machineID,
		targetTemplateID: session.TargetTemplateID,
		ec2:              nil,
		machine:          machine,
		template:         controller.Config.Targets[session.TargetTemplateID],
	}
	loss, err := recordedPlacementLoss(&effective, &controller.Config, executor)
	if err != nil {
		return nil, err
	}
	if loss != nil {
		return TargetLossClassificationLost{Value: loss}, nil
	}
	if core.PlacementNoLongerConfigured(effective.Target, effective.MachineID, effective.TargetRuntime, &controller.Config) {
		return TargetLossClassificationLost{Value: &evidence}, nil
	}
	host := session.TargetTemplateID
	if effective.MachineID != nil {
		host = effective.MachineID.String()
	}
	backend, err := targets.BackendLocator(effective.Target, &effective, &controller.Config)
	if err != nil {
		return nil, err
	}
	availability, availabilityErr := targetAvailabilityForRecord(controller, &effective, executor, false)
	if availabilityErr == nil {
		switch availability {
		case targets.TargetAvailabilityReachable:
			return TargetLossClassificationReachable{}, nil
		case targets.TargetAvailabilityMissing:
			return TargetLossClassificationMissing{}, nil
		default:
		}
	}
	// The host answered as unreachable, a fact the person acts on; a probe
	// that failed is the controller's own failure and stays unmarked. Restoring
	// access lets the same request succeed, so the refusal is not final.
	unconfirmed := core.RefusalPreconditionf("SSH host %s is unreachable and not confirmed gone. Restore access to it", host)
	var instance core.Ec2InstanceRef
	var found bool
	if _, recorded := recordedSSHIdentity(&effective); recorded {
		instance, found, err = recordedEc2HostForSessionChecked(&effective)
	} else {
		instance, found, err = ec2RecordEvidence(core.LookupEc2HostForLocatorChecked(&backend))
	}
	if err != nil {
		return nil, err
	}
	if !found {
		if availabilityErr != nil {
			return nil, fmt.Errorf("SSH host %s could not be checked: %w", host, availabilityErr)
		}
		return nil, unconfirmed
	}
	profile := "default"
	if instance.AwsProfile != nil {
		profile = *instance.AwsProfile
	}
	gone, err := ec2InstanceGone(context.Background(), &instance, executor)
	if err != nil {
		return nil, fmt.Errorf("EC2 host %s: the instance state could not be checked. Fix AWS access for region %s and profile %s, then run the command again: %w",
			host, instance.Region, profile, err)
	}
	if !gone {
		if availabilityErr != nil {
			return nil, fmt.Errorf("SSH host %s could not be checked: %w", host, availabilityErr)
		}
		source, err := ResumeMoveRecoverySource(controller, sessionID)
		// Restoring access or terminating the instance lets the same request
		// succeed, so these refusals are not final.
		switch {
		case err != nil:
			return nil, core.RefusalPreconditionf("EC2 host %s is not terminated but is unreachable. Restore access to it, or terminate it in AWS if it is no longer needed", host)
		case source.Notice.LiveCheckpoint:
			return nil, core.RefusalPreconditionf("EC2 host %s is not terminated but is unreachable. Restore access to it, or terminate it in AWS if it is no longer needed; the session then restores from the live checkpoint taken at %s", host, source.Notice.CreatedAt)
		default:
			return nil, core.RefusalPreconditionf("EC2 host %s is not terminated but is unreachable. Restore access to it, or terminate it in AWS if it is no longer needed; the session then restores from the checkpoint archive taken at %s", host, source.Notice.CreatedAt)
		}
	}
	evidence.noteEc2Loss(&effective, &instance)
	return TargetLossClassificationLost{Value: &evidence}, nil
}

func ec2InstanceGone(ctx context.Context, instance *core.Ec2InstanceRef, executor core.CommandExecutor) (_ bool, err error) {
	ctx, finish := core.CommandExecutorContext(ctx, executor, "EC2 instance state query")
	defer finish(&err)
	cloud := NewEc2Cloud(&instance.Region, instance.AwsProfile, executor).withContext(ctx)
	instances, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []string{instance.InstanceID}})
	if Ec2AwsErrorCode(err, "InvalidInstanceID.NotFound") {
		if instance.Account == nil || *instance.Account == "" {
			return false, errors.New("EC2 host record has no account; instance absence is unconfirmed")
		}
		account, err := cloud.Account(ctx)
		if err != nil {
			return false, fmt.Errorf("AWS caller identity query failed: %w", err)
		}
		if account != *instance.Account {
			return false, errors.New("AWS caller account does not match EC2 host record")
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("EC2 instance state query failed: %w", err)
	}
	if len(instances) != 1 || aws.ToString(instances[0].InstanceId) != instance.InstanceID {
		return false, errors.New("EC2 response does not identify the requested instance")
	}
	if instances[0].State == nil || instances[0].State.Name == "" {
		return false, errors.New("EC2 response missing instance state")
	}
	state := instances[0].State.Name
	if state == "shutting-down" {
		return false, errors.New("the EC2 instance is still shutting down; retry shortly")
	}
	return state == "terminated", nil
}

func classifyResumeEnvironment(ctx context.Context, controller *Controller, sessionID string, executor core.CommandExecutor) resumeEnvironment {
	return classifyResumeEnvironmentWithEC2Lookup(ctx, controller, sessionID, executor, core.LookupEc2HostForLocator)
}

func classifyResumeEnvironmentWithEC2Lookup(ctx context.Context, controller *Controller, sessionID string, executor core.CommandExecutor, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)) resumeEnvironment {
	environment, err := probeResumeEnvironment(ctx, controller, sessionID, executor, lookup)
	if err != nil {
		return resumeEnvironmentUnknown{value: err}
	}
	return environment
}

func probeResumeEnvironment(ctx context.Context, controller *Controller, sessionID string, executor core.CommandExecutor, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)) (resumeEnvironment, error) {
	backend, root, err := controller.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	availability, err := TargetAvailability(controller, sessionID, executor)
	if err != nil {
		return nil, err
	}
	switch availability {
	case targets.TargetAvailabilityMissing:
		available, err := retainedContainerCheckoutAvailable(controller, sessionID, &backend, executor)
		if err != nil {
			return nil, err
		}
		if available {
			return resumeEnvironmentRetainedContainerMissing{}, nil
		}
		return resumeEnvironmentAbsent{}, nil
	case targets.TargetAvailabilityUnreachable:
		if instance, found := lookup(&backend); found {
			gone, err := ec2InstanceGone(ctx, &instance, executor)
			if err != nil {
				return nil, err
			}
			if gone {
				return resumeEnvironmentAbsent{}, nil
			}
		}
		return nil, errors.New("the target engine is unreachable")
	case targets.TargetAvailabilityReachable:
	}
	live, err := resumeWorkerLive(workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root))
	if err != nil {
		return nil, err
	}
	checkout, err := probeResumeCheckout(controller, sessionID, &backend, root, executor)
	if err != nil {
		return nil, err
	}
	return checkout.classify(controller, sessionID, &backend, executor, live, nil)
}

var errResumeLivenessUnstaged = errors.New("installed worker cannot report liveness")

func resumeWorkerLive(output core.CommandOutput, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	if output.Status == targets.WorkerControlUnstagedStatus {
		return false, errResumeLivenessUnstaged
	}
	if output.Status != 0 {
		return false, fmt.Errorf("worker liveness probe failed: %s", core.LossyUTF8(output.Stderr))
	}
	switch value := strings.TrimSpace(core.LossyUTF8(output.Stdout)); value {
	case "alive", "starting":
		return true, nil
	case "dead":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected worker liveness response %s", core.RustDebugString(value))
	}
}

// classify decides repair versus restore for a reachable environment.
// Preflight may lack liveness, but a retained runtime or native home still
// proves a missing checkout needs Git-only repair. Only a known dead worker
// can establish absence. Admission always supplies authoritative liveness.
func (checkout resumeCheckoutEvidence) classify(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor, live bool, liveErr error) (resumeEnvironment, error) {
	if live {
		if checkout.present {
			return resumeEnvironmentLiveWorker{}, nil
		}
		return resumeEnvironmentCheckoutMissing{}, nil
	}
	switch checkout.recovery {
	case "partial", "checkout-partial":
		if checkout.present {
			return resumeEnvironmentParentDataMissing{}, nil
		}
		return resumeEnvironmentCheckoutMissing{}, nil
	case "recoverable", "nothing", "absent":
	default:
		return nil, fmt.Errorf("unexpected parent runtime response %s", core.RustDebugString(checkout.recovery))
	}
	session := controller.State.Sessions.Index(sessionID)
	profile, err := controller.Config.NamedProfile(session.LastProfile)
	if err != nil {
		return nil, err
	}
	native, err := directoryAvailable(backend, targets.TargetProfileHome(backend, sessionID, &profile), executor)
	if err != nil {
		return nil, err
	}
	runtime := checkout.recovery == "recoverable"
	if !checkout.present {
		if _, hasEngine := backend.ContainerEngine(); runtime || native || hasEngine {
			return resumeEnvironmentCheckoutMissing{}, nil
		}
		if liveErr != nil {
			return nil, liveErr
		}
		return resumeEnvironmentAbsent{}, nil
	}
	switch {
	case (!runtime || !native) && session.NativeSessionID != nil:
		return resumeEnvironmentParentDataMissing{}, nil
	case !runtime:
		// A cross-harness Move clears the native ID, but a lost journal
		// still needs the durable queue. A missing home alone is expected.
		moved, err := controller.movedWithoutNativeHistory(session)
		if err != nil {
			return nil, err
		}
		if moved {
			return resumeEnvironmentParentDataMissing{}, nil
		}
	}
	return resumeEnvironmentWorkerMissing{}, nil
}

// missingDirectory is a session's working directory that missingCheckout
// proved absent.
type missingDirectory struct {
	path string
	// sshHost is the SSH host that holds it, without the login; empty for
	// this computer.
	sshHost string
}

// traceCommand is the command a refusal about the directory names so the
// reader can find it. The refusal's words reach every client, so they name
// no path; this writes the one daemon log line, scoped to the session, that
// `mj trace --session` shows with the path. It is a warning so that a log
// filter set to warnings keeps it. Call it only for a refusal that is
// returned, once per refusal.
func (m *missingDirectory) traceCommand(sessionID string) string {
	attributes := []any{"session_id", sessionID, "path", m.path}
	if m.sshHost != "" {
		attributes = append(attributes, "ssh_host", m.sshHost)
	}
	slog.Warn("refused: the session's working directory is missing", attributes...)
	return core.MjCommand("trace --session " + sessionID)
}

// missingCheckout changes the normal lifecycle only on proven absence. It is
// nil when the directory exists or its absence is not proven.
func (c *Controller) missingCheckout(sessionID string, executor core.CommandExecutor) *missingDirectory {
	session := c.State.Sessions.GetShared(sessionID)
	if owns, _ := c.State.OwnsEnvironment(sessionID); !owns || session == nil || session.Target == nil {
		return nil
	}
	unknown := func(err error) {
		slog.Warn("cannot check working directory, continuing normal checkout checks", "session_id", sessionID, "failure", err)
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		unknown(err)
		return nil
	}
	path, err := resumeCheckoutDirectory(c, sessionID, &backend)
	if err != nil {
		unknown(err)
		return nil
	}
	if path == "" {
		return nil
	}
	present, err := directoryAvailable(&backend, path, executor)
	if err != nil {
		unknown(err)
		return nil
	}
	if present {
		return nil
	}
	missing := &missingDirectory{path: path}
	if backend.SSH != nil {
		missing.sshHost = core.SSHHostName(backend.SSH.Destination)
	}
	return missing
}
