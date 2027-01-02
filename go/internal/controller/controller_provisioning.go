// Port of mj-controller/src/controller/provisioning.rs.

// Session provisioning, rollback, and worker-side Git bootstrap.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

//sumtype:decl
type repositorySeed interface{ isRepositorySeed() }

type repositorySeedConfiguredBundle struct{}

type repositorySeedRestore struct {
	value *core.ArchiveManifest
}

func (repositorySeedConfiguredBundle) isRepositorySeed() {}
func (repositorySeedRestore) isRepositorySeed()          {}

// A cross-target Move keeps its source until the destination owns the
// session. Reserve a distinct name even when both targets share an engine.
func provisionedResourceName(sessionID string) (string, bool, error) {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return "", false, err
	}
	if operation != nil && !operation.InPlace &&
		(operation.Phase == core.MovePhaseTransferring ||
			operation.Phase == core.MovePhaseRestoring ||
			operation.Phase == core.MovePhaseDestinationStarting) {
		name, err := core.MoveResourceName(sessionID, operation.OperationID)
		if err != nil {
			return "", false, err
		}
		return name, true, nil
	}
	name, err := core.ResourceName(sessionID)
	if err != nil {
		return "", false, err
	}
	return name, false, nil
}

// Run the container host's Git cache cleanup in the background, after the
// launch that owes it has prepared its own snapshot. The launch does not wait
// for the cleanup or learn its result; failures are logged.
//
// The cleanup is safe to stop and the next launch repeats it, so it does not
// hold daemon handoff admission. Instead the handoff cancels it: once the
// gate is draining or closed the cleanup's processes are stopped, and one that
// has not started does not start. `make_executor` builds the executor from the
// cancellation token when the work begins, never while it is queued. Returns
// the task for a caller that wants to wait for it.
func deferGitCacheGc(gate *core.Gate, gc buildcache.PendingCloneCacheGc, makeExecutor func(context.Context) core.CommandExecutor) *core.JoinHandle[struct{}] {
	if gate.IsDraining() {
		slog.Debug("container Git cache GC deferred to a later launch while the daemon hands off")
		return nil
	}
	return core.Spawn(func() struct{} {
		cancelled, cancel := context.WithCancel(context.Background())
		defer cancel()
		work := core.SpawnBlocking(func() struct{} {
			if cancelled.Err() != nil {
				return struct{}{}
			}
			executor := makeExecutor(cancelled)
			if err := gc.Run(executor); err != nil {
				if cancelled.Err() != nil {
					slog.Debug("container Git cache GC stopped for the daemon handoff", "error", alternateErrorText(err))
				} else {
					slog.Warn("container Git cache GC failed; a later launch will repeat it", "error", alternateErrorText(err))
				}
			}
			return struct{}{}
		})
		// The wait for the drain ends with the work, so nothing outlives it.
		waiting, stopWaiting := context.WithCancel(context.Background())
		defer stopWaiting()
		draining := make(chan struct{})
		go func() {
			if gate.WaitUntilDraining(waiting) == nil {
				close(draining)
			}
		}()
		select {
		case <-work.Done():
		case <-draining:
			cancel()
		}
		if _, err := work.Join(context.Background()); err != nil {
			slog.Warn("container Git cache GC task panicked", "error", err.Error())
		}
		return struct{}{}
	})
}

// How many sub-agent children may be brought up inside one container at the
// same time.
//
// Starting a child means starting a harness, and a harness start inside a
// container is expensive, especially while its reviewer is active. Measured
// on a local Podman
// target, ten children started one after another each reached their harness
// in about seven seconds, while four started at once left two or three of
// them past the 300-second harness-startup wait. Admitting two at a time
// keeps a burst slower but finished, instead of fast and failed.
const containerStartAdmission int = 2

// The admission gate for one container, created on first use.
//
// Keyed by the container the children share. A bare target has no gate: a
// child there is an ordinary process on a whole machine, and twenty
// sequential and four concurrent starts measured 2.8 seconds each.
func containerStartGate(locator *core.TargetsTargetLocator) *async.Semaphore {
	var container string
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker,
		core.TargetsTargetLocatorAppleContainer,
		core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
		container = locator.ContainerID
	default:
		return nil
	}
	gates, ok := containerStartGateGates.Get()
	if !ok {
		// A racing first use sets once; every caller then reads the winner.
		containerStartGateGates.Set(async.NewMutex(map[string]*async.Semaphore{}))
		gates, _ = containerStartGateGates.Get()
	}
	locked := gates.Lock()
	defer gates.Unlock()
	gate, ok := (*locked)[container]
	if !ok {
		gate = async.NewSemaphore(containerStartAdmission)
		(*locked)[container] = gate
	}
	return gate
}

// Nested in `container_start_gate` in Rust.
var containerStartGateGates async.OnceLock[*async.Mutex[map[string]*async.Semaphore]]

// Take a start slot of the container's gate. A child that has to queue shows
// the wait as its own stage, from the moment it begins waiting until it is
// admitted, so the queue is visible and is not mistaken for a stalled stage.
// The wait ends with ctx, which Rust's dropped future does for it.
func admitContainerStart(ctx context.Context, gate *async.Semaphore, executor core.CommandExecutor) (*async.SemaphorePermit, error) {
	if permit, ok := gate.TryAcquire(); ok {
		return permit, nil
	}
	waiting := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageWaitingForStartSlot})
	defer waiting.End()
	return gate.Acquire(ctx)
}

// Whether starting a child worker can be tried again.
//
// Only a worker that provably never published its control socket qualifies:
// it owns no relay, no journal and no harness, so a second start cannot
// duplicate or corrupt work. A refusal is never retried, because it names a
// precondition that a second attempt would meet in exactly the same way, and
// a cancelled operation is not retried either.
func subagentStartIsRetryable(errorArg error) bool {
	if _, refused := core.RefusalOf(errorArg); refused {
		return false
	}
	if strings.Contains(alternateErrorText(errorArg), "operation cancelled") {
		return false
	}
	var failure sessionruntime.WorkerStartupFailure
	return errors.As(errorArg, &failure) && !failure.ReachedSocket && !failure.OwnershipUnknown
}

type provisioningFailureDisposition int

const (
	// A freshly registered session has no durable history to retain.
	provisioningFailureDispositionDiscard provisioningFailureDisposition = iota
	// Resume owns rollback to the archived record and checkpoint lineage.
	provisioningFailureDispositionPreserve
)

type repositorySetup struct {
	plan            core.CommandPlan
	managedCheckout *preparedManagedCheckout
	// What the creation command reported about the container it made. Worker
	// preparation in the same launch reads the mounts from it instead of
	// asking the engine again.
	createdContainer *targets.CreationObservation
}

type preparedWorkerPayload struct {
	backend          core.TargetsTargetLocator
	workerRoot       string
	launch           *core.WorkerLaunchConfig
	settings         []byte
	stagedAwsProfile *string
}

func (p *preparedWorkerPayload) prepareHarness(sessionID string, executor core.CommandExecutor) error {
	timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "prepare harness after checkout")
	defer timing.End()
	if p.launch != nil {
		syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
		defer syncing.End()
		if err := workerstaging.PrepareInstalledManagedHarness(&syncing, &p.backend, p.workerRoot, p.launch, p.settings); err != nil {
			return err
		}
	}
	return nil
}

// Run one create to its end. `recovering` is set when a restarted
// daemon finishes a create its predecessor's shutdown interrupted: the
// attempt's leftovers are retired first and the record returns to its
// registered form.
//
// `grant_commit` is called once, after the worker is up and before the
// session is written `Running`; a refusal is a cancel that won, which
// rolls the create back. `interrupted` says whether daemon shutdown
// stopped the create, in which case nothing is rolled back and the next
// daemon finishes it from the durable create intent.
func (c *Controller) RunCreate(ctx context.Context, sessionID string, executor core.CommandExecutor, rememberLaunchChoices bool, recovering bool, grantCommit func() error, interrupted func() bool) error {
	_, err := store.Run(ctx, sessionID, "run create", executor, func(ctx context.Context) (struct{}, error) {
		ownsEnvironment, known := c.State.OwnsEnvironment(sessionID)
		if !known {
			return struct{}{}, errors.New("create has no environment binding")
		}
		permit, err := store.Require(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if err := permit.VerifyCachedTarget(&c.State); err != nil {
			return struct{}{}, err
		}
		child := c.State.Subagents.ContainsKey(sessionID)
		// Teardown must still run after a person cancels the create. Every
		// teardown below leaves a record that restarts it, so daemon shutdown
		// may stop it.
		cleanup := core.NewShutdownOnly(executor)
		var previousFailure *string
		start := func() (*string, error) {
			if recovering {
				if err := c.resetInterruptedCreate(ctx, sessionID, ownsEnvironment, cleanup); err != nil {
					return nil, err
				}
			}
			for {
				var (
					payload preparedWorkerPayload
					attempt error
				)
				if ownsEnvironment {
					payload, attempt = c.prepareOwnedCreate(ctx, sessionID, executor, child, rememberLaunchChoices)
				} else {
					payload, attempt = c.prepareBorrowedCreate(ctx, sessionID, executor)
				}
				var native *string
				result := attempt
				if attempt == nil {
					native, result = func() (*string, error) {
						if !ownsEnvironment {
							if gate := containerStartGate(&payload.backend); gate != nil {
								admitted, err := admitContainerStart(ctx, gate, executor)
								if err != nil {
									return nil, err
								}
								defer admitted.Release()
							}
						}
						nativeSessionID, _, err := c.connectAndStartWorker(ctx, sessionID, executor, &payload, ownsEnvironment)
						if err != nil {
							if child {
								err = explainProcessExhaustion(err, &payload.backend, sessionID)
							}
							return nil, err
						}
						return &nativeSessionID, nil
					}()
				}
				if result != nil && !ownsEnvironment && previousFailure == nil && !interrupted() && subagentStartIsRetryable(result) {
					first := alternateErrorText(result)
					previousFailure = &first
					noteNewSessionLaunchFailure(sessionID, result)
					slog.Warn("sub-agent start failed; removing its worker and starting it once more",
						"session_id", sessionID, "error", first)
					// The create stays unfinished throughout, so a daemon that
					// stops here leaves the second attempt to the next one.
					if err := c.resetInterruptedCreate(ctx, sessionID, ownsEnvironment, cleanup); err != nil {
						return nil, err
					}
					continue
				}
				return native, result
			}
		}
		nativeSessionID, startErr := start()
		if startErr == nil {
			startErr = core.OffAsyncWorker(func() error {
				return core.ReachTestHook("create_before_running_commit")
			})
		}
		if startErr == nil {
			startErr = grantCommit()
		}
		if startErr == nil {
			if err := c.MarkWorkerConnected(ctx, sessionID, nativeSessionID); err != nil {
				return struct{}{}, err
			}
			owner, err := store.Require(ctx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, owner.FinishRestart(ctx)
		}
		failure := startErr
		if previousFailure != nil {
			failure = fmt.Errorf("attempt 1: %s; attempt 2: %s", *previousFailure, alternateErrorText(failure))
		}
		return struct{}{}, c.failCreate(ctx, sessionID, failure, cleanup, interrupted)
	})
	return err
}

func (c *Controller) prepareOwnedCreate(ctx context.Context, sessionID string, executor core.CommandExecutor, child bool, rememberLaunchChoices bool) (preparedWorkerPayload, error) {
	total := workerlaunch.NewLaunchPhaseTimer(sessionID, "provision session")
	defer total.End()
	// Provisioning looks the token up only when a step takes it (#3021).
	repositories, err := c.provisionSessionTargetWithFailureDisposition(
		ctx,
		sessionID,
		executor,
		c.lazySessionGithubToken(ctx, sessionID),
		provisioningFailureDispositionPreserve,
		repositorySeedConfiguredBundle{},
		rememberLaunchChoices,
		func() bool { return false },
	)
	if err != nil {
		return preparedWorkerPayload{}, err
	}
	var payload preparedWorkerPayload
	if child {
		// Report paths under the checkout must wait for the clone to finish.
		if err := executeRepositorySetup(sessionID, &repositories, executor); err != nil {
			return preparedWorkerPayload{}, err
		}
		backend, _, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return preparedWorkerPayload{}, err
		}
		if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
			return preparedWorkerPayload{}, err
		}
		payload, err = c.installWorkerPayload(ctx, sessionID, executor, repositories.createdContainer)
		if err != nil {
			return preparedWorkerPayload{}, err
		}
	} else {
		_, installed, err := executeConcurrentLanes(
			func() (struct{}, error) {
				return struct{}{}, executeRepositorySetup(sessionID, &repositories, executor)
			},
			func() (preparedWorkerPayload, error) {
				return c.installWorkerPayload(ctx, sessionID, executor, repositories.createdContainer)
			},
		)
		if err != nil {
			return preparedWorkerPayload{}, err
		}
		payload = installed
	}
	if err := payload.prepareHarness(sessionID, executor); err != nil {
		return preparedWorkerPayload{}, err
	}
	return payload, nil
}

func (c *Controller) prepareBorrowedCreate(ctx context.Context, sessionID string, executor core.CommandExecutor) (preparedWorkerPayload, error) {
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return preparedWorkerPayload{}, err
	}
	if err := core.VerifyLocator(&backend, sessionID); err != nil {
		return preparedWorkerPayload{}, err
	}
	syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	defer syncing.End()
	// A borrowed child's report directory is already recorded, so creating
	// it on the target does not depend on staging the worker files.
	_, staged, err := executeConcurrentLanes(
		func() (struct{}, error) {
			return struct{}{}, c.prepareSubagentReportDir(sessionID, &backend, &syncing)
		},
		func() (workerlaunch.StagedWorkerProfile, error) {
			return c.prepareWorkerFilesFor(ctx, sessionID, &backend, workerRoot, &syncing,
				workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall}, workerstaging.LaunchHistoryStored{})
		},
	)
	if err != nil {
		return preparedWorkerPayload{}, err
	}
	if err := core.ReachTestHook("subagent_create_before_worker_start"); err != nil {
		return preparedWorkerPayload{}, err
	}
	return preparedWorkerPayload{backend: backend, workerRoot: workerRoot, settings: staged.Settings, stagedAwsProfile: staged.AwsProfile}, nil
}

// failCreate ends a create that did not reach Running and returns the failure
// its caller reports.
//
// A create that daemon shutdown interrupted keeps its record and everything it
// built: the durable create intent makes the next daemon retire that and
// provision again. Any other failure is final. The decision is read at the
// moment of failure from the one owner of the fact, the create's lifecycle
// control.
func (c *Controller) failCreate(ctx context.Context, sessionID string, failure error, cleanup core.CommandExecutor, interrupted func() bool) error {
	if interrupted() {
		slog.Info("session creation interrupted by daemon shutdown; the next daemon finishes it",
			"session_id", sessionID, "error", alternateErrorText(failure))
		return fmt.Errorf("the Mjolnir daemon stopped during this launch: %w", failure)
	}
	failure = c.withLoginRemedy(sessionID, failure)
	if err := c.failStartup(ctx, sessionID, failure, cleanup); err != nil {
		return fmt.Errorf("startup cleanup remains pending: %s: %w", alternateErrorText(err), failure)
	}
	return failure
}

// remediedLaunchFailure is a launch failure worded with the login step that
// fixes it. It still matches the error it words.
type remediedLaunchFailure struct {
	text  string
	cause error
}

func (e *remediedLaunchFailure) Error() string { return e.text }
func (e *remediedLaunchFailure) Unwrap() error { return e.cause }

// withLoginRemedy adds login instructions to a failure to authenticate, so the
// record and the caller of the create both get them. A sub-agent's failure
// goes to its parent agent as it is.
func (c *Controller) withLoginRemedy(sessionID string, failure error) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || c.State.Subagents.ContainsKey(sessionID) {
		return failure
	}
	var startupFailure sessionruntime.WorkerStartupFailure
	var preparationFailure sessiontypes.HarnessPreparationFailure
	var harnessFailure core.WorkerHarnessStartupFailure
	if !errors.As(failure, &startupFailure) && !errors.As(failure, &preparationFailure) && !errors.As(failure, &harnessFailure) {
		return failure
	}
	original := alternateErrorText(failure)
	text := launchFailureText(&c.Config, session, original, "retry the launch")
	if text == original {
		return failure
	}
	return &remediedLaunchFailure{text: text, cause: failure}
}

// failStartup records why a startup failed for good, then removes what it
// built.
//
// The record comes first. Teardown can outlast a daemon that is stopping, and
// `StartupCleanup` is what makes the next daemon finish it; any other state
// would leave a record naming a worker that no longer exists.
func (c *Controller) failStartup(ctx context.Context, sessionID string, errorArg error, cleanup core.CommandExecutor) error {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	previous := *current
	prefix := "worker bootstrap failed: "
	if c.State.Subagents.ContainsKey(sessionID) {
		prefix = "sub-agent startup failed: "
	}
	cause := prefix + noteNewSessionLaunchFailure(sessionID, errorArg)
	var kind core.SessionFailureKind
	if refusal, refused := core.RefusalOf(errorArg); refused && refusal.IsFinal() {
		kind = core.SessionFailureFinalLaunch
	}
	applyFailedStartup(&c.State, sessionID, kind, cause)
	if err := c.persistSessionTransitionOrRestore(sessionID, &previous, "record failed startup before teardown"); err != nil {
		return err
	}
	return c.CleanupFailedStartupControlled(ctx, sessionID, cleanup, nil)
}

// Return an interrupted create's record to its registered form after
// retiring what the attempt built.
//
// Retire-then-provision is used because several provisioning steps are
// not safe to re-enter (a persisted managed worktree is never planned
// again, `podman run --name` fails when the container exists, a clone
// refuses a populated workspace). Retirement is idempotent, so an attempt
// that is interrupted again is reset again by the next daemon.
func (c *Controller) resetInterruptedCreate(ctx context.Context, sessionID string, ownsEnvironment bool, cleanup core.CommandExecutor) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	// The states an unfinished create's record can be in.
	if !store.HoldsCreateIntent(session.State) {
		return fmt.Errorf("session %s is %s, not an unfinished create", sessionID, session.State.AsStr())
	}
	if ownsEnvironment {
		if err := c.retireFailedCreateEnvironment(ctx, sessionID, cleanup); err != nil {
			return err
		}
	} else if err := stopBorrower(ctx, sessionID, &c.Config, cleanup); err != nil {
		return fmt.Errorf("clean up the interrupted attempt's worker: %w", err)
	}
	record := c.State.Sessions.GetMut(sessionID)
	if ownsEnvironment {
		// With no environment there is no checkout to remove: planning
		// only records `managed_worktree`, and `execute_repository_setup`
		// creates the checkout after the environment is reserved.
		// Forgetting the plan is therefore enough when the stop came
		// before the reservation.
		if managed := record.ManagedWorktree; managed != nil {
			record.ManagedWorktree = nil
			directory := managed.SourceProjectDirectory
			record.ProjectDirectory = &directory
		}
		record.Target = nil

	}
	record.State = core.SessionStateProvisioning
	record.LastError, record.LastFailure = nil, nil
	record.ACPSessionTitle = nil
	record.NativeSessionID = nil
	record.UpdatedAt = now()
	return store.ResetSessionForCreateRetry(record)
}

func (c *Controller) retireFailedCreateEnvironment(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	// A target reservation can be durable before the session placement is published.
	environment, err := store.SessionEnvironment(sessionID)
	if err != nil {
		return err
	}
	if environment != nil {
		if environment.OwnerSessionID != sessionID {
			return errors.New("cannot retire a borrowed environment")
		}
		if _, _, err := retireOwnedEnvironment(ctx, *environment, &c.Config, executor, BranchDispositionDelete, CheckoutDispositionRemove); err != nil {
			return fmt.Errorf("retire the failed create environment: %w", err)
		}
	}
	return nil
}

// Finish a failed startup without reopening its relay or replaying work.
//
// No deadline bounds the commands: removing a large root takes as long as its
// disk needs (#1921). Daemon shutdown stops them, and the record makes the next
// daemon run them again.
func (c *Controller) CleanupFailedStartupControlled(ctx context.Context, sessionID string, executor core.CommandExecutor, failures *core.FailureLog) error {
	_, err := store.RunBlocking(ctx, sessionID, "finish failed startup controlled", executor, func(ctx context.Context) (struct{}, error) {
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return struct{}{}, errors.New("cleanup session disappeared")
		}
		previous := *current
		if previous.State != core.SessionStateStartupCleanup {
			return struct{}{}, errors.New("session is not awaiting startup cleanup")
		}
		child := c.State.Subagents.ContainsKey(sessionID)
		ownsEnvironment, known := c.State.OwnsEnvironment(sessionID)
		if !known {
			return struct{}{}, errors.New("failed startup has no environment binding")
		}
		started := time.Now()
		var outcome error
		if ownsEnvironment {
			outcome = c.retireFailedCreateEnvironment(ctx, sessionID, executor)
		} else {
			outcome = stopBorrower(ctx, sessionID, &c.Config, executor)
		}
		if outcome != nil && (executor.ShutdownInterrupted() || (executor.CancellationRequestedWithoutDeadline() && core.CancellationOnlyError(outcome))) {
			// Leave the pending record for host fencing or daemon recovery.
			return struct{}{}, core.RetryScheduled(outcome)
		}
		record := c.State.Sessions.GetMut(sessionID)
		record.UpdatedAt = now()
		cause := "startup failed"
		if previous.LastError != nil {
			cause = *previous.LastError
		}
		cause, _, found := strings.Cut(cause, "; startup cleanup failed:")
		// The text still records the failed startup, so it keeps its kind.
		kind := previous.FailureKind()
		if outcome == nil {
			record.State = core.SessionStateError
			record.SetLastFailure(kind, cause)
			if ownsEnvironment {
				record.Target = nil
			}
		} else {
			failed := fmt.Sprintf("%s; startup cleanup failed: %s", cause, alternateErrorText(outcome))
			record.SetLastFailure(kind, failed)
		}
		elapsed := time.Since(started).Milliseconds()
		if outcome == nil {
			slog.Info("failed startup cleanup finished", "session_id", sessionID, "elapsed_ms", elapsed, "outcome", "succeeded")
		} else {
			slog.Log(ctx, failures.Level(outcome), "failed startup cleanup remains pending; retry in 30s", "session_id", sessionID, "elapsed_ms", elapsed, "error", alternateErrorText(outcome))
		}
		archive := outcome == nil && child
		if archive {
			record.Archived = true
		}
		var notice *l10n.Message
		if outcome != nil && !found {
			words := l10n.Msg("Cleanup after the failed launch did not finish. Mjolnir will retry it automatically.")
			notice = &words
		}
		if err := store.SaveStartupCleanupOutcome(record, archive, notice); err != nil {
			c.State.Sessions.Insert(sessionID, previous)
			return struct{}{}, fmt.Errorf("record startup cleanup outcome: %w", err)
		}
		return struct{}{}, core.RetryScheduled(outcome)
	})
	return err
}

// FailInterruptedCreate settles a recovery that could not prepare its host.
// Teardown that is still pending is not an error here: the record asks for it
// and the daemon retries it.
func (c *Controller) FailInterruptedCreate(ctx context.Context, sessionID string, cause error, executor core.CommandExecutor) error {
	err := c.failStartup(ctx, sessionID, cause, core.NewShutdownOnly(executor))
	if errors.Is(err, core.ErrRetryScheduled) {
		return nil
	}
	return err
}

func (c *Controller) reserveProvisioningTarget(sessionID string, target core.TargetLocator) error {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return errors.New("session disappeared before target reservation")
	}
	record.Target = target
	return c.persistSessionState(sessionID)
}

func (c *Controller) provisionSessionWithFailureDisposition(ctx context.Context, sessionID string, executor core.CommandExecutor, githubToken core.GithubTokenSource, failureDisposition provisioningFailureDisposition, repositorySeed repositorySeed) error {
	repositories, err := c.provisionSessionTargetWithFailureDisposition(
		ctx,
		sessionID,
		executor,
		githubToken,
		failureDisposition,
		repositorySeed,
		// Resume is the only production caller; it reopens a
		// directory the user already chose, so it keeps the history.
		true,
		// Resume is cancelled and rolled back to its archived record.
		func() bool { return false },
	)
	if err != nil {
		return err
	}
	err = executeRepositorySetup(sessionID, &repositories, executor)
	if err != nil && failureDisposition == provisioningFailureDispositionDiscard {
		return c.failCreate(ctx, sessionID, err, core.NewShutdownOnly(executor), func() bool { return false })
	}
	return err
}

// provisionedTarget is what the creation closure of
// `provision_session_target_with_failure_disposition` produced (Rust: the
// tuple `(locator, remainder, bundle, build_cache, creation_observation)`).
type provisionedTarget struct {
	locator             core.TargetLocator
	remainder           core.CommandPlan
	bundle              *core.ProjectBundleSpec
	buildCache          *core.SessionBuildCache
	creationObservation *targets.CreationObservation
	// EC2 clones the bundle after discovering its locator.
	githubToken core.GithubTokenSource
}

func (c *Controller) provisionSessionTargetWithFailureDisposition(ctx context.Context, sessionID string, executor core.CommandExecutor, githubToken core.GithubTokenSource, failureDisposition provisioningFailureDisposition, repositorySeed repositorySeed, rememberLaunchChoices bool, interrupted func() bool) (repositorySetup, error) {
	return store.Run(ctx, sessionID, "provision session target with failure disposition", executor, func(ctx context.Context) (repositorySetup, error) {
		targetTiming := workerlaunch.NewLaunchPhaseTimer(sessionID, "plan checkout and provision target")
		defer targetTiming.End()
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return repositorySetup{}, fmt.Errorf("unknown session %s", sessionID)
		}
		session := *current
		if session.State != core.SessionStateProvisioning {
			return repositorySetup{}, fmt.Errorf("session %s is not provisioning", sessionID)
		}
		prepared, err := c.prepareProvisioningPlan(sessionID, &session, executor, githubToken)
		if err != nil {
			if failureDisposition == provisioningFailureDispositionDiscard {
				return repositorySetup{}, c.failCreate(ctx, sessionID, err, core.NewShutdownOnly(executor), interrupted)
			}
			return repositorySetup{}, err
		}
		current = c.State.Sessions.GetShared(sessionID)
		if current == nil {
			panic("session retained after managed worktree preparation")
		}
		session = *current
		checkout, err := c.State.Checkout(sessionID)
		if err != nil {
			return repositorySetup{}, err
		}
		projectDirectory, hasProjectDirectory := checkout.ProjectDirectory()
		// Keep planning, preflight, creation, and locator discovery in one
		// result so the caller's failure disposition applies to every error.
		created, resultErr := c.createProvisionedTarget(ctx, sessionID, &session, prepared.template, executor, githubToken, repositorySeed, projectDirectory, hasProjectDirectory)
		var plan core.CommandPlan
		var createdContainer *targets.CreationObservation
		switch {
		case resultErr != nil && failureDisposition == provisioningFailureDispositionPreserve:
		// The caller's disposition keeps the failure.
		case resultErr != nil:
			// Every failure from here, before or after the target was
			// reserved, goes through the one rollback: failure on record
			// with the target still named, retirement on an executor the
			// create's cancellation cannot stop, and only then `Error`.
			return repositorySetup{}, c.failCreate(ctx, sessionID, resultErr, core.NewShutdownOnly(executor), interrupted)
		default:
			createdContainer = created.creationObservation
			backend, err := targets.BackendLocator(created.locator, c.State.Sessions.GetShared(sessionID), &c.Config)
			if err != nil {
				return repositorySetup{}, err
			}
			var containerSettings *core.ContainerSettings
			if _, isContainer := backend.ContainerEngine(); isContainer {
				requested := core.ContainerSettingsRequested(&session)
				containerSettings = &requested
			}
			if err := applyNewSessionProvisioningResult(&c.State, sessionID, async.Result[core.TargetLocator]{Value: created.locator}); err != nil {
				return repositorySetup{}, err
			}
			// Holds a create after its target exists, so a test can restart
			// the daemon in the middle of it.
			if err := core.ReachTestHook("create_after_target_provisioned"); err != nil {
				return repositorySetup{}, err
			}
			if core.TestHooksEnabled() && os.Getenv("MJ_TEST_HOOK") == "create_after_target_provisioned" {
				if directory, ok := os.LookupEnv("MJ_TEST_HOOK_DIR"); ok {
					marker := filepath.Join(directory, "create_after_target_provisioned.fail")
					switch err := os.Remove(marker); {
					case err == nil:
						return repositorySetup{}, errors.New("test requested a one-shot launch failure after target provisioning")
					case errors.Is(err, os.ErrNotExist):
					default:
						return repositorySetup{}, fmt.Errorf("read the launch failure test marker: %w", err)
					}
				}
			}
			record := c.State.Sessions.GetMut(sessionID)
			if record == nil {
				panic("session retained after target creation")
			}
			if record.TargetRuntime == nil {
				return repositorySetup{}, errors.New("selected runtime disappeared")
			}
			runtime := *record.TargetRuntime
			runtime.ContainerSettings = containerSettings
			record.TargetRuntime = &runtime
			record.BuildCache = created.buildCache
			provisioned := c.State.Sessions.GetShared(sessionID)
			if provisioned.Target == nil {
				return repositorySetup{}, errors.New("provisioned target disappeared")
			}
			located, err := targets.BackendLocator(provisioned.Target, provisioned, &c.Config)
			if err != nil {
				return repositorySetup{}, err
			}
			if located.Kind == core.TargetsTargetLocatorAwsEc2 {
				if created.bundle == nil {
					return repositorySetup{}, errors.New("AWS provisioning requires a project bundle")
				}
				plan, resultErr = targets.ProvisionOnLocatorPlan(&located, sessionID, created.bundle, created.githubToken)
			} else {
				plan = created.remainder
			}
		}
		if resultErr != nil && failureDisposition == provisioningFailureDispositionDiscard {
			return repositorySetup{}, c.failCreate(ctx, sessionID, resultErr, core.NewShutdownOnly(executor), interrupted)
		}
		if resultErr == nil && rememberLaunchChoices {
			if err := c.rememberLaunchDirectory(sessionID); err != nil {
				return repositorySetup{}, err
			}
		}
		if err := c.persistSessionState(sessionID); err != nil {
			return repositorySetup{}, err
		}
		if resultErr != nil {
			return repositorySetup{}, resultErr
		}
		return repositorySetup{plan: plan, managedCheckout: prepared.managedCheckout, createdContainer: createdContainer}, nil
	})
}

// Creation must use the image whose platform passed worker preflight.
type provisioningPlan struct {
	template        core.TargetTemplate
	managedCheckout *preparedManagedCheckout
}

// prepareProvisioningPlan is the `preparation` closure of
// `provision_session_target_with_failure_disposition`: validates the target
// and profile, records the runtime, runs the binary and harness preflights
// and plans the managed checkout.
func (c *Controller) prepareProvisioningPlan(sessionID string, session *core.SessionRecord, executor core.CommandExecutor, githubToken core.GithubTokenSource) (*provisioningPlan, error) {
	selected, err := c.Config.ConfiguredTarget(session.TargetTemplateID)
	if err != nil {
		return nil, err
	}
	// Before the runtime is recorded, so a container never starts
	// without an entry whose secret is missing.
	if err := selected.EnsureReady(session.TargetTemplateID); err != nil {
		return nil, err
	}
	profile, ok := c.Config.Profiles[session.LastProfile]
	if !ok {
		return nil, errors.New("harness profile disappeared before provisioning")
	}
	runtime, err := validatedProvisioningTargetRuntime(&c.Config, session, selected)
	if err != nil {
		return nil, err
	}
	// The target's environment is part of what the harness reads, so it can
	// supply what the profile needs.
	site, err := runtime.LaunchSite(session.NoGithubCredentials)
	site.TargetID = session.TargetTemplateID
	if err != nil {
		return nil, err
	}
	if reason, refused := profile.RefusalAt(session.LastProfile, site); refused {
		return nil, core.ProfileRefusal(session.LastProfile, reason)
	}
	// The placement saved once the target exists records the machine
	// this template runs on.
	record := c.State.Sessions.GetMut(sessionID)
	if machineID, ok := c.Config.TemplateMachineID(session.TargetTemplateID); ok {
		record.MachineID = &machineID
	} else {
		record.MachineID = nil
	}
	if session.TargetRuntime == nil {
		record.TargetRuntime = &runtime
		if err := c.persistSessionState(sessionID); err != nil {
			return nil, err
		}
	}
	resolved, err := sessionWorkerTarget(&c.Config, session.BundleID, session.TargetTemplateID, executor)
	if err != nil {
		return nil, err
	}
	profile, ok = c.Config.Profiles[session.LastProfile]
	if !ok {
		return nil, errors.New("harness profile disappeared during provisioning")
	}
	func() {
		timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "preflight worker binary")
		defer timing.End()
		err = resolved.Preflight(executor)
	}()
	if err != nil {
		return nil, err
	}
	func() {
		timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "preflight harness")
		defer timing.End()
		err = workerstaging.PreflightHarness(resolved.Template, &profile, executor)
	}()
	if err != nil {
		return nil, err
	}
	timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "plan managed checkout")
	defer timing.End()
	managed, planned, err := c.planManagedRawWorktree(sessionID, executor, ManagedCheckoutGithubToken(c.Config.Github, githubToken))
	if err != nil {
		return nil, err
	}
	plan := &provisioningPlan{template: resolved.Template}
	if planned {
		plan.managedCheckout = &managed
	}
	return plan, nil
}

// ValidateRetryLaunchPlacement is whether a failed first launch can run its
// stored request again under the current configuration: its profile is still
// configured (a turned-off profile is allowed, as for any named profile), its
// target still takes new work, and the target's access settings are the ones
// the launch recorded. Retry Launch asks it before it contacts a host, and
// both Resume preflights ask it (RuntimeState.ResumeWithoutRestore). Worker
// availability is checked locally, without probing or pinning.
func (c *Controller) ValidateRetryLaunchPlacement(session *core.SessionRecord) error {
	if _, err := c.Config.NamedProfile(session.LastProfile); err != nil {
		return err
	}
	selected, err := c.Config.EnsureTargetEnabled(session.TargetTemplateID)
	if err != nil {
		return err
	}
	if _, err := validatedProvisioningTargetRuntime(&c.Config, session, selected); err != nil {
		return err
	}
	return c.validateResumeWorker(session, session.TargetTemplateID, selected)
}

func validatedProvisioningTargetRuntime(config *core.Config, session *core.SessionRecord, selected core.TargetTemplate) (core.TargetRuntimeSettings, error) {
	runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(selected, config.Guardian)
	if recorded := session.TargetRuntime; recorded != nil {
		if selected.Container() != nil {
			runtime.ExecutionPolicy = recorded.ExecutionPolicy
		}
		runtime.MachineFingerprint = recorded.MachineFingerprint
		runtime.ToolCache = recorded.ToolCache
		runtime.ContainerSettings = recorded.ContainerSettings
		if !sameTargetRuntimeSettings(recorded, &runtime) {
			return core.TargetRuntimeSettings{}, core.RefusalPreconditionf("Target access settings changed before provisioning. Destroy the session and create it again.")
		}
	}
	return runtime, nil
}

// sameTargetRuntimeSettings is Rust's `==` on the settings: equal when they
// write the same JSON, which treats an absent map and an empty one alike as
// Rust's maps do. A settings value that cannot be written differs.
func sameTargetRuntimeSettings(left, right *core.TargetRuntimeSettings) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

// createProvisionedTarget is the `result` closure of
// `provision_session_target_with_failure_disposition`: plans the creation,
// reserves the target, prepares the caches and runs the creation plan.
func (c *Controller) createProvisionedTarget(ctx context.Context, sessionID string, session *core.SessionRecord, resolvedTemplate core.TargetTemplate, executor core.CommandExecutor, source core.GithubTokenSource, repositorySeed repositorySeed, projectDirectory string, hasProjectDirectory bool) (provisionedTarget, error) {
	target, err := backendTarget(resolvedTemplate, session.ResourceAllocation, containerOverridesForSession(session))
	if err != nil {
		return provisionedTarget{}, err
	}
	if err := c.addRiverRuntime(session, &target, executor); err != nil {
		return provisionedTarget{}, err
	}
	nitroCache, err := provisioningNitroBuildCache(resolvedTemplate, session.ProjectBundle(&c.Config))
	if err != nil {
		return provisionedTarget{}, err
	}
	runtimeMounts := append([]core.AdditionalMount(nil), session.AdditionalMounts...)
	// The mounts this container runs with, not the ones the session
	// stores: a forced downgrade belongs to the host the container
	// lands on, so it is decided here every time and never written
	// over the user's choice.
	for _, notice := range enforceOverlayCapableMounts(&target, runtimeMounts, executor) {
		executor.NotifyNotice(notice)
	}
	for _, notice := range dropNitroHostDirectories(&target, &runtimeMounts) {
		executor.NotifyNotice(notice)
	}
	if _, guestLocal := nitroCache.(nitroBuildCacheGuestLocal); guestLocal {
		executor.NotifyNotice(l10n.Msg("This Nitro sandbox keeps its mbx build cache inside the VM, so its first build starts cold. Set `build_cache.remote` on the host to share CI's cache (see Project environments)."))
	}
	var bundle *core.ProjectBundleSpec
	if !hasProjectDirectory {
		var spec core.ProjectBundleSpec
		if restore, isRestore := repositorySeed.(repositorySeedRestore); isRestore {
			// Move's verified snapshot owns the checkout being restored.
			// The session's ordinary checkpoint may predate this checkout.
			var hasCutoff bool
			_, hasCutoff, err = sessionHistoryCutoff(session)
			if err != nil {
				return provisionedTarget{}, err
			}
			historyCutoffOriginDelta := false
			if hasCutoff {
				if restore.value != nil {
					historyCutoffOriginDelta = manifestHasHistoryCutoffOriginDelta(restore.value)
				} else {
					historyCutoffOriginDelta, err = checkpointHasHistoryCutoffOriginDelta(session)
					if err != nil {
						return provisionedTarget{}, err
					}
				}
			}
			switch {
			case historyCutoffOriginDelta:
				spec, err = backendSessionBundle(session, &c.Config, executor)
			case restore.value != nil:
				spec, err = bundleFromManifestForSession(restore.value, session, &c.Config)
			default:
				spec, err = checkpointBundle(session, &c.Config)
			}
		} else {
			spec, err = backendSessionBundle(session, &c.Config, executor)
		}
		if err != nil {
			return provisionedTarget{}, err
		}
		bundle = &spec
	}
	if bundle != nil {
		if err := applySessionHistoryCutoff(session, &c.Config, bundle); err != nil {
			return provisionedTarget{}, err
		}
	}
	var githubToken core.GithubTokenSource
	if bundle != nil && source != nil {
		githubToken = core.GithubTokenSource(func() (*string, error) {
			credentials := workerlaunch.NewLaunchPhaseTimer(sessionID, "resolve GitHub credentials")
			defer credentials.End()
			token, err := source()
			if err != nil {
				return nil, fmt.Errorf("resolve GitHub credentials for session: %w", err)
			}
			return token, nil
		}).Once()
	}
	var containerGithubToken *string
	if !session.NoGithubCredentials {
		containerGithubToken, err = configureGithubTokenEnvironment(&target, githubToken)
		if err != nil {
			return provisionedTarget{}, err
		}
	}
	if (containerGithubToken != nil || session.NoGithubCredentials) && bundle != nil {
		useGithubHTTPSURLs(bundle)
	}
	cgroups, haveCgroups, err := preflightLaunchTarget(resolvedTemplate, &target, executor)
	if err != nil {
		return provisionedTarget{}, err
	}
	var preflight *targets.CgroupCapabilities
	if haveCgroups {
		preflight = &cgroups
	}
	enforceCgroupCapableLimits(&target, preflight, executor)
	resourceName, movingWorkspace, err := provisionedResourceName(sessionID)
	if err != nil {
		return provisionedTarget{}, err
	}
	// Reserve physical ownership before creation, including a target
	// whose creation or locator discovery later fails. Rollback uses
	// the same owner and writer inventory as ordinary teardown.
	reservedTarget, err := locatorAfterProvisionNamed(resolvedTemplate, &target, sessionID, nil, executor, resourceName)
	if err != nil {
		return provisionedTarget{}, err
	}
	if err := c.reserveProvisioningTarget(sessionID, reservedTarget); err != nil {
		return provisionedTarget{}, err
	}
	// The user asked for this session back, so a half-removed container of its
	// own must not keep the name the restored one needs.
	if _, isRestore := repositorySeed.(repositorySeedRestore); isRestore {
		if err := targets.FinishInterruptedRemoval(&target, resourceName, sessionID, executor); err != nil {
			return provisionedTarget{}, err
		}
	}

	toolCache := buildcache.ToolCachePrepare(&c.Config, session.TargetTemplateID, &runtimeMounts, executor)
	// Record placement before creating fixed container mounts. A crash
	// after creation must not leave a mount whose location was lost.
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("session retained during provisioning")
	}
	if record.TargetRuntime == nil {
		return provisionedTarget{}, errors.New("selected runtime disappeared")
	}
	placed := *record.TargetRuntime
	placed.ToolCache = toolCache
	record.TargetRuntime = &placed

	if err := c.persistSessionState(sessionID); err != nil {
		return provisionedTarget{}, err
	}
	var preparedCache *buildcache.PreparedCloneCache
	if bundle != nil && !movingWorkspace {
		var exact *buildcache.ExactCheckout
		if session.Checkout != nil && !session.Checkout.NoLaterHistory {
			destination, err := sessionCheckoutDestination(session, &c.Config, session.Checkout.RepositoryID)
			if err != nil {
				return provisionedTarget{}, err
			}
			exact = &buildcache.ExactCheckout{Destination: destination, Commit: session.Checkout.Commit}
		}
		preparedCache, err = buildcache.Prepare(&target, sessionID, bundle, &runtimeMounts, githubToken, exact,
			workerstaging.PublishHostWorker, executor)
		if err != nil {
			return provisionedTarget{}, err
		}
	}
	if preparedCache != nil && preparedCache.PendingGC != nil {
		gc := *preparedCache.PendingGC
		preparedCache.PendingGC = nil
		deferGitCacheGc(core.UpgradeGate(), gc, func(cancelled context.Context) core.CommandExecutor {
			return core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(cancelled)
		})
	}
	// A failed creation plan removes the snapshot the cache prepared; Rust
	// discards a failed removal.
	cleanupCache := func() {
		if preparedCache != nil {
			_ = preparedCache.Cleanup(executor)
		}
	}
	// Mounts are fixed when the container is created, so the build
	// cache is decided here, before the provisioning plan is built.
	buildCache := buildcache.MbxPrepare(&target, session, &runtimeMounts, executor)
	var provision core.CommandPlan
	switch {
	case hasProjectDirectory:
		provision, err = targets.ProvisionBareProjectPlan(&target, sessionID, projectDirectory)
	case bundle == nil:
		err = errors.New("project bundle disappeared during provisioning")
	case target.Kind == core.TargetsTargetTemplateLocalBare:
		var workerRoot string
		_, workerRoot, err = c.workerPlacement(ctx, sessionID)
		if err == nil {
			provision, err = targets.ProvisionLocalBundlePlan(bundle, workerRoot, githubToken)
		}
	default:
		var identity core.InstanceIdentity
		identity, err = store.OwnershipIdentity()
		if err == nil {
			options := targets.ProvisionOptions{MachineFingerprint: placed.MachineFingerprint}
			if session.NoGithubCredentials {
				options.GithubToken = githubToken
			}
			if remote, isRemote := nitroCache.(nitroBuildCacheRemote); isRemote {
				options.NitroMbxRemote = &remote.value
			}
			provision, err = targets.ProvisionPlanNamed(
				&target,
				sessionID,
				identity.String(),
				bundle,
				runtimeMounts,
				session.ContainerWorkspace,
				resourceName,
				options,
			)
		}
	}
	if err != nil {
		cleanupCache()
		return provisionedTarget{}, err
	}
	// The GitHub token must stay off the command line. Secret-sourced
	// target environment values are not passed to the engine at all:
	// they reach the worker through `launch.json`.
	if containerGithubToken != nil {
		if err := provision.ProvideTargetEnvironmentSecret(&target, "GH_TOKEN", *containerGithubToken); err != nil {
			cleanupCache()
			return provisionedTarget{}, err
		}
	}

	started := time.Now()
	var creationObservation *targets.CreationObservation
	locator, remainder, err := provisionTargetCreationPlan(
		&provision,
		&target,
		executor,
		func([]core.CommandOutput) (string, bool) { return "", false },
		func(outputs []core.CommandOutput) (core.TargetLocator, error) {
			// The engine's run command is one step of the creation plan
			// (Git installation follows it); its warning names this VM.
			if _, isRemote := nitroCache.(nitroBuildCacheRemote); isRemote {
				warning := fmt.Sprintf("warning: %s starts without the remote mbx cache: ", resourceName)
				found := false
				var reason string
				for index := range outputs {
					for _, line := range rustLines(core.LossyUTF8(outputs[index].Stderr)) {
						if rest, ok := strings.CutPrefix(line, warning); ok {
							reason, found = rest, true
							break
						}
					}
					if found {
						break
					}
				}
				if found {
					executor.NotifyNotice(l10n.Msg("This Nitro sandbox started without the shared mbx build cache: %s. Builds use the cache inside the VM.", reason))
				}
			}
			var first *core.CommandOutput
			if len(outputs) != 0 {
				first = &outputs[0]
			}
			locator, err := locatorAfterProvisionNamed(resolvedTemplate, &target, sessionID, first, executor, resourceName)
			if err != nil {
				return nil, err
			}
			// Creation owns HOME readiness before checkout and worker
			// staging split into independent background operations.
			// An SSH Podman creation script does that itself, in the
			// same SSH command that starts the container, and reports
			// the container's mounts when it is done.
			backend, err := targets.BackendLocator(locator, session, &c.Config)
			if err != nil {
				return nil, err
			}
			var observed *targets.CreationObservation
			if first != nil {
				observed = targets.CreationObservationOf(first)
			}
			switch {
			case observed != nil:
				creationObservation = observed
			case backend.Kind == core.TargetsTargetLocatorSshPodman:
				return nil, errors.New("the SSH Podman creation did not report its container's mounts, so its home directory was not initialized")
			default:
				if err := targets.InitializeContainerHome(&backend, executor); err != nil {
					return nil, err
				}
			}
			return locator, nil
		},
	)
	slog.Debug("provisioning plan execution completed", "session_id", sessionID, "elapsed_ms", time.Since(started).Milliseconds())
	if err != nil {
		return provisionedTarget{}, err
	}
	return provisionedTarget{
		locator:             locator,
		remainder:           remainder,
		bundle:              bundle,
		buildCache:          buildCache,
		creationObservation: creationObservation,
		githubToken:         githubToken,
	}, nil
}

// rememberLaunchDirectory records the directory and host a launch used, so
// the next launch offers them.
func (c *Controller) rememberLaunchDirectory(sessionID string) error {
	var targetTemplateID *string
	if session := c.State.Sessions.GetShared(sessionID); session != nil {
		id := session.TargetTemplateID
		targetTemplateID = &id
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	directory := core.SourceProjectDirectory(checkout)
	var host *string
	if targetTemplateID != nil {
		switch template := c.Config.Targets[*targetTemplateID].(type) {
		case core.TargetTemplateLocalBare:
			local := "local"
			host = &local
		case core.TargetTemplateSshBare:
			name := template.SSH.Host
			host = &name
		default:
		}
	}
	if directory != nil && host != nil {
		c.State.RememberProjectDirectory(*host, *directory)
		return store.RememberProjectDirectory(*host, *directory)
	}
	return nil
}

func (c *Controller) MarkWorkerConnected(ctx context.Context, sessionID string, nativeSessionID *string) error {
	return c.markWorkerConnected(ctx, sessionID, nativeSessionID, nil, nil)
}

// markWorkerConnected publishes a connected worker and, when workspaceID is
// set, moves the session and its detached drafts there in the same write. A
// durable Resume advances to post_running in that write.
func (c *Controller) markWorkerConnected(ctx context.Context, sessionID string, nativeSessionID *string, workspaceID *string, resumeOperationID *string) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if session.Target == nil {
		return fmt.Errorf("session %s has no provisioned target", sessionID)
	}
	updatedAt := now()
	aws, err := store.MarkSessionWorkerConnectedInWorkspace(ctx, sessionID, nativeSessionID, updatedAt, workspaceID, resumeOperationID)
	if err != nil {
		return err
	}
	session = c.State.Sessions.GetMut(sessionID)
	if session == nil {
		panic("session disappeared after its worker connection was saved")
	}
	session.State = core.SessionStateRunning
	// The store's clear_placement_loss trigger cleared it with the state.
	session.PlacementLoss = ""
	aws.Apply(session)
	if nativeSessionID != nil {
		native := *nativeSessionID
		session.NativeSessionID = &native
	}
	if workspaceID != nil {
		session.WorkspaceID = *workspaceID
	}
	session.UpdatedAt = updatedAt
	session.LastError = nil
	return nil
}

func (c *Controller) installWorkerPayload(ctx context.Context, sessionID string, executor core.CommandExecutor, createdContainer *targets.CreationObservation) (preparedWorkerPayload, error) {
	timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "prepare worker payload")
	defer timing.End()
	// Worker/profile installation is independent of repository cloning.
	syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	defer syncing.End()
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return preparedWorkerPayload{}, err
	}
	launch, staged, err := c.stageWorkerFilesFor(
		ctx,
		sessionID,
		&backend,
		workerRoot,
		&syncing,
		workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall},
		workerstaging.LaunchHistoryStored{},
		createdContainer,
	)
	if err != nil {
		return preparedWorkerPayload{}, err
	}
	if err := installAttachedResources(&c.State, sessionID, &backend, workerRoot, &syncing); err != nil {
		return preparedWorkerPayload{}, err
	}
	return preparedWorkerPayload{
		backend:          backend,
		workerRoot:       workerRoot,
		launch:           launch,
		settings:         staged.Settings,
		stagedAwsProfile: staged.AwsProfile,
	}, nil
}

func (c *Controller) connectAndStartWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, payload *preparedWorkerPayload, initializeWorkspace bool) (string, bool, error) {
	backend, workerRoot, stagedAwsProfile := &payload.backend, payload.workerRoot, payload.stagedAwsProfile
	nativeSessionID, err := store.Run(ctx, sessionID, "connect and start worker", executor, func(ctx context.Context) (string, error) {
		syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
		defer syncing.End()
		if initializeWorkspace {
			err := func() error {
				timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "initialize workspace")
				defer timing.End()
				if err := installInheritedGitSettings(executor, backend, sessionID); err != nil {
					return err
				}
				return c.initializeNetworkWorkspaces(ctx, sessionID, backend, &syncing)
			}()
			if err != nil {
				return "", err
			}
		}
		session := c.State.Sessions.GetShared(sessionID)
		if session == nil {
			return "", fmt.Errorf("unknown session %s", sessionID)
		}
		profile, ok := c.Config.Profiles[session.LastProfile]
		if !ok {
			return "", fmt.Errorf("unknown profile %s", session.LastProfile)
		}
		readinessStage := workerstaging.BridgeReadinessStage(&profile)
		reconnectPlan, err := targets.ReconnectPlan(backend, sessionID)
		if err != nil {
			return "", err
		}
		reconnect := &reconnectPlan.Commands[0]
		readiness := func() (string, error) {
			timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "start worker and await native session")
			defer timing.End()
			relay, err := func() (*sessionruntime.RelayClient, error) {
				starting := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageStarting})
				defer starting.End()
				owner, err := store.Require(ctx, sessionID)
				if err != nil {
					return nil, err
				}
				if session.Target == nil {
					return nil, errors.New("worker start has no durable target")
				}
				if err := workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, session.Target, executor, backend, workerRoot, &c.Config.Github, &stagedAwsProfile, payload.settings); err != nil {
					return nil, err
				}
				return sessionruntime.ConnectStartedWorkerStatus(ctx, reconnect, sessionID, executor, backend, workerRoot)
			}()
			if err != nil {
				return "", err
			}
			defer relay.Close()
			return sessionruntime.WaitForNativeSessionInStage(ctx, relay, executor, readinessStage, profile.Kind)
		}
		native, err := readiness()
		if err != nil {
			// The diagnosis reads the worker's state, so it runs before the
			// worker is stopped.
			return "", workerstaging.WorkerProbeDiagnosis(executor, backend, workerRoot, sessionID, err)
		}
		return native, nil
	})
	if err != nil {
		return "", false, err
	}
	return nativeSessionID, true, nil
}

const maxLaunchDiagnosticBytes int = 64 * 1024

const retainedLaunchDiagnostics int = 20

// Record a failed new-session launch consistently across every failure arm:
// log the failure with the session id (so `logs/mj-*.log` names the session)
// and save the local diagnostic file. Returns the underlying error chain
// annotated with the diagnostic path, which the caller stores in `last_error`
// so the reason travels to `mj sessions`, `mj wait`, and `mj events`.
func noteNewSessionLaunchFailure(sessionID string, errorArg error) string {
	return noteNewSessionLaunchFailureIn(core.CurrentDataLayout().DiagnosticsDir(), sessionID, errorArg)
}

func noteNewSessionLaunchFailureIn(directory string, sessionID string, errorArg error) string {
	original := alternateErrorText(errorArg)
	slog.Debug("session launch failed", "session_id", sessionID, "error", original)
	path, err := persistLaunchFailureTo(directory, sessionID, original)
	var failure core.WorkerHarnessStartupFailure
	if errors.As(errorArg, &failure) && failure.WorkingDirectoryUnavailable() {
		if err != nil {
			slog.Warn("could not save the worker startup diagnostic", "session_id", sessionID, "error", err)
		}
		return workerstaging.WorkspaceMissingDetail(sessionID)
	}
	if err != nil {
		return fmt.Sprintf("%s; saving the local diagnostic failed: %s", original, alternateErrorText(err))
	}
	return fmt.Sprintf("%s; full diagnostic saved to %s", original, path)
}

func persistLaunchFailureTo(directory string, sessionID string, detail string) (string, error) {
	if err := core.ValidateID("session", sessionID); err != nil {
		return "", err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return "", fmt.Errorf("create launch diagnostics directory %s: %w", directory, err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(directory, sessionID+"-launch-error.txt")
	detail = boundedLaunchDiagnostic(detail)
	body := fmt.Sprintf("Mjolnir session launch failure\nsession: %s\nat: %s\n\n%s\n", sessionID, now(), detail)
	if err := core.AtomicWrite(path, []byte(body)); err != nil {
		return "", err
	}
	if err := pruneLaunchDiagnostics(directory); err != nil {
		return "", err
	}
	return path, nil
}

func boundedLaunchDiagnostic(detail string) string {
	if len(detail) <= maxLaunchDiagnosticBytes {
		return detail
	}
	// `str::is_char_boundary`: the start of a code point, or either end.
	isCharBoundary := func(index int) bool {
		return index == 0 || index == len(detail) || (index < len(detail) && utf8.RuneStart(detail[index]))
	}
	headEnd := maxLaunchDiagnosticBytes / 4
	for !isCharBoundary(headEnd) {
		headEnd--
	}
	tailBytes := maxLaunchDiagnosticBytes - headEnd
	tailStart := len(detail) - tailBytes
	for !isCharBoundary(tailStart) {
		tailStart++
	}
	return detail[:headEnd] + "\n\n[... launch diagnostic truncated ...]\n\n" + detail[tailStart:]
}

func pruneLaunchDiagnostics(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	type diagnostic struct {
		modified time.Time
		path     string
	}
	var diagnostics []diagnostic
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) || !strings.HasSuffix(name, "-launch-error.txt") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		diagnostics = append(diagnostics, diagnostic{modified: info.ModTime(), path: filepath.Join(directory, name)})
	}
	sort.SliceStable(diagnostics, func(i, j int) bool { return diagnostics[i].modified.After(diagnostics[j].modified) })
	if len(diagnostics) > retainedLaunchDiagnostics {
		for _, old := range diagnostics[retainedLaunchDiagnostics:] {
			if err := os.Remove(old.path); err != nil {
				return fmt.Errorf("prune old launch diagnostic %s: %w", old.path, err)
			}
		}
	}
	return nil
}

func applyNewSessionProvisioningResult(state *core.StateState, sessionID string, result async.Result[core.TargetLocator]) error {
	record := state.Sessions.GetMut(sessionID)
	if result.Err == nil {
		record.Target = result.Value
		// Provisioning has completed, but Running is reserved for a
		// successful worker handshake.
		record.State = core.SessionStateDisconnected
		record.UpdatedAt = now()
		record.LastError = nil
		return nil
	}
	record.State = core.SessionStateError
	record.Target = nil
	record.UpdatedAt = now()
	lastError := "session provisioning failed: " + alternateErrorText(result.Err)
	record.LastError = &lastError
	return result.Err
}

// Add credential guidance when the ACP startup response identified an auth
// failure. The original diagnostic is retained, including any log path.
func launchFailureText(config *core.Config, session *core.SessionRecord, detail string, retry string) string {
	profileID := session.LastProfile
	profile, ok := config.Profiles[profileID]
	if !ok {
		return detail
	}
	// The worker puts the failure before the bridge's stderr tail.
	cause, _, _ := strings.Cut(detail, "\n")
	cause = strings.TrimSuffix(cause, "\r")
	typed := strings.Contains(cause, fmt.Sprintf("initialize ACP bridge (%s):", core.PromptAuthRequiredMarker)) ||
		strings.Contains(cause, fmt.Sprintf("create ACP session (%s):", core.PromptAuthRequiredMarker))
	// Older workers flatten ACP responses without a code. Only the known
	// signatures from the ACP error itself merit credential guidance.
	reported := false
	for _, marker := range []string{"initialize ACP bridge: ", "create ACP session: ", "ACP protocol failed: "} {
		if _, after, found := strings.Cut(cause, marker); found {
			reported = core.TextReportsAuthFailure(after) ||
				(profile.Kind == core.HarnessKindMuse && strings.HasPrefix(after, "Muse Code is not logged in"))
			break
		}
	}
	if !typed && !reported {
		return detail
	}
	// The session's host decided which of the profile's variables counted, and
	// its target's environment can supply what the profile does not. When the
	// target's environment cannot be read again, only a value the profile
	// gives has a known place.
	site := core.ProfileOnlySite(session.HostOS(config))
	siteKnown := false
	targetRuntime, err := session.TargetRuntimeSettings(config)
	if err == nil {
		site = core.ProfileOnlySite(targetRuntime.HostOS())
		if launch, err := targetRuntime.LaunchSite(session.NoGithubCredentials); err == nil {
			site, siteKnown = launch, true
		}
	}
	profileSettings := fmt.Sprintf("in Settings > Agent Profiles > %s > Environment variables", profileID)
	// What to change for envKey, and where: the variable or secret the
	// launch's value comes from.
	where := func(envKey string) (string, string) {
		source := profile.OriginAt(envKey, site)
		if source.Origin == core.ValueOriginTarget {
			source = targetRuntime.EnvironmentOrigin(envKey)
		}
		name := envKey
		if source.Name != "" {
			name = source.Name
		}
		switch source.Origin {
		case core.ValueOriginEntry:
			return name, profileSettings
		case core.ValueOriginTarget:
			return name, "in the target's environment in Settings > Runtimes"
		case core.ValueOriginProcess:
			return name, fmt.Sprintf("in the environment Mjolnir started with and run `%s`", core.MjCommand("daemon restart"))
		case core.ValueOriginSecret:
			return "secret " + name, "in Mjolnir's secrets file, " + core.SecretsPath()
		case core.ValueOriginDshStore:
			return name, fmt.Sprintf("in DSH's Models settings for its home, %s", profile.Home)
		case core.ValueOriginDshDotenv:
			return name, fmt.Sprintf("in the .env file in DSH's home, %s", profile.Home)
		case core.ValueOriginSignIn:
			return name, fmt.Sprintf("by running `%s`", core.MjCommand("login --profile "+profileID))
		case core.ValueOriginNone:
			if !siteKnown {
				return name, profileSettings + ", or in the target's environment in Settings > Runtimes"
			}
		}
		return name, "where it is set"
	}
	// Whose credentials a cloud provider uses: the profile's when it selects
	// that provider itself; otherwise only where the session runs is known.
	selectedByTarget, targetSelects := profile.TargetSelectedClaudeProvider(site)
	used := "used by the profile"
	if !siteKnown {
		used = "the session uses"
	}
	updateKey := func(envKey string) string {
		name, place := where(envKey)
		return fmt.Sprintf("Update %s %s", name, place)
	}
	var remedy string
	switch scheme := profile.AuthSchemeAt(nil, site).(type) {
	case core.AuthSchemeApiKey:
		remedy = updateKey(scheme.EnvKey)
	case core.AuthSchemeInlineApiKey:
		remedy = fmt.Sprintf("Update the selected provider's experimental_bearer_token in %s",
			core.DescribeConfig(profile.Home, profile.CodexProfile))
	case core.AuthSchemeAws:
		env := profile.EnvironmentAt(site)
		switch {
		case scheme.MissingWorkspace(env, site.OS):
			remedy = fmt.Sprintf("Set %s for %s %s", scheme.Workspace, scheme.Provider, profileSettings)
		case scheme.SkipsAuth(env, site.OS):
			name, place := where(scheme.SkipAuth)
			remedy = fmt.Sprintf("Claude skips authentication for %s. Check %s %s", scheme.Provider, name, place)
		case profile.SuppliesAPIKey(scheme.APIKey, site):
			remedy = updateKey(scheme.APIKey)
		case targetSelects:
			remedy = fmt.Sprintf("The target's environment selects %s. Refresh the AWS credentials where the session runs", scheme.Provider)
		case targets.TargetEnvironmentOverridesAWS(site.Environment, site.OS, scheme):
			remedy = "The target's environment sets AWS variables, so Mjolnir forwards no AWS credentials to it. Refresh the AWS credentials that the profile's or the target's environment gives the session for " + scheme.Provider
		default:
			remedy = "Refresh the AWS credentials " + used + " for " + scheme.Provider
		}
	case core.AuthSchemeCloudProvider:
		if targetSelects {
			remedy = fmt.Sprintf("The target's environment selects %[1]s. Refresh the %[1]s credentials where the session runs", selectedByTarget.Provider)
		} else {
			remedy = fmt.Sprintf("Refresh the %s credentials %s", scheme.Provider, used)
		}
	case core.AuthSchemeDaemon:
		return fmt.Sprintf("%s. For River sign-in run %s", detail, core.MjCommand("login --profile "+profileID))
	case core.AuthSchemeNoAuthentication:
		return detail
	default:
		// The scheme already answered for a Claude cloud provider, so what the
		// environment names here are tokens.
		var claudeTokens []string
		if profile.Kind == core.HarnessKindClaude {
			if auth, ok := core.ClaudeEnvironmentAuthFromForTarget(profile.EnvironmentAt(site), site.OS); ok {
				claudeTokens = auth.Tokens
			}
		}
		storedLogin := fmt.Sprintf("For a stored login, run `%s`", core.MjCommand("login --profile "+profileID))
		if profile.Kind == core.HarnessKindClaude {
			storedLogin += fmt.Sprintf(". For a stored setup token, run `%s`", core.MjCommand("login --profile "+profileID+" --setup-token"))
		}
		switch {
		case len(claudeTokens) > 0:
			refresh := make([]string, 0, len(claudeTokens))
			for _, name := range claudeTokens {
				source, place := where(name)
				if source == name {
					source = "it"
				}
				refresh = append(refresh, fmt.Sprintf("If the launch uses %s, refresh %s %s", name, source, place))
			}
			remedy = fmt.Sprintf("%s. %s. If the target selects a Claude cloud provider, refresh that provider's credentials",
				strings.Join(refresh, ". "), storedLogin)
		case profile.Kind == core.HarnessKindClaude:
			remedy = fmt.Sprintf("%s. For credentials supplied by the profile or target, update ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN or CLAUDE_CODE_OAUTH_TOKEN where it is set, or refresh the selected Claude cloud provider's credentials", storedLogin)
		case profile.Kind == core.HarnessKindCodex:
			remedy = fmt.Sprintf("%s. If the profile or target supplies credentials, update OPENAI_API_KEY, CODEX_API_KEY or CODEX_ACCESS_TOKEN where it is set", storedLogin)
		case profile.Kind == core.HarnessKindKimi:
			remedy = fmt.Sprintf("%s. If the profile or target supplies KIMI_API_KEY, update it where it is set", storedLogin)
		default:
			remedy = fmt.Sprintf("Run `%s`", core.MjCommand("login --profile "+profileID))
		}
	}
	return fmt.Sprintf("Authentication failed while starting profile %s. %s. Then %s.\n%s", profileID, remedy, retry, detail)
}

// Mark a startup failed while its record still names its target, so the record
// is true while teardown removes that target.
func applyFailedStartup(state *core.StateState, sessionID string, kind core.SessionFailureKind, cause string) {
	record := state.Sessions.GetMut(sessionID)
	record.State = core.SessionStateStartupCleanup
	record.UpdatedAt = now()
	record.SetLastFailure(kind, cause)
}

func installAttachedResources(state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor) error {
	if backend.Kind != core.TargetsTargetLocatorAwsEc2 {
		return nil
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if len(session.AdditionalMounts) == 0 {
		return nil
	}
	for _, resource := range session.AdditionalMounts {
		install, err := core.CommandOnLocator(
			core.SshTrafficClassBulk,
			backend,
			sessionID,
			[]string{
				workerRoot + "/hel",
				"worker",
				"install-resource",
				"--destination",
				resource.Destination,
			},
			"stream attached resource",
		)
		if err != nil {
			return err
		}
		err = checkpoint.StreamResource(resource.Source, func(stream io.Reader) error {
			_, err := executeCheckedWithStdin(executor, &install, stream)
			return err
		})
		if err != nil {
			return fmt.Errorf("stream attached resource %s: %w", resource.Source, err)
		}
	}
	return nil
}

// Run two independent target setup lanes at the same time and wait for both.
// The first lane's failure wins deterministically when both fail, and neither
// lane is abandoned while it may still own a transfer or subprocess.
//
// The lanes run under the caller's context, which carries the worker permit
// (Rust: `capture` and `scope_blocking` on the second lane's thread).
func executeConcurrentLanes[A any, B any](first func() (A, error), second func() (B, error)) (A, B, error) {
	type secondResult struct {
		value B
		err   error
	}
	done := make(chan secondResult, 1)
	go func() {
		var result secondResult
		defer func() {
			if recovered := recover(); recovered != nil {
				p := async.CapturePanic(recovered)
				slog.Error("concurrent target lane panicked", "panic", p.Error(), "stack", p.Stack)
				result.err = fmt.Errorf("concurrent target lane panicked: %s", core.CommandThreadPanicMessage(recovered))
			}
			done <- result
		}()
		result.value, result.err = second()
	}()
	firstValue, firstErr := func() (value A, err error) {
		// A panicking first lane still waits for the second before the panic
		// goes on, as a thread scope joins its threads.
		defer func() {
			if recovered := recover(); recovered != nil {
				<-done
				panic(recovered)
			}
		}()
		return first()
	}()
	secondOutcome := <-done
	var zeroA A
	var zeroB B
	switch {
	case firstErr != nil:
		return zeroA, zeroB, firstErr
	case secondOutcome.err != nil:
		return zeroA, zeroB, secondOutcome.err
	}
	return firstValue, secondOutcome.value, nil
}

func executeRepositorySetup(sessionID string, setup *repositorySetup, executor core.CommandExecutor) error {
	timing := workerlaunch.NewLaunchPhaseTimer(sessionID, "materialize checkout")
	defer timing.End()
	if setup.managedCheckout != nil {
		err := func() error {
			cloning := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageCloning})
			defer cloning.End()
			return setup.managedCheckout.Execute(executor)
		}()
		if err != nil {
			return err
		}
	}
	plan := &setup.plan
	if len(plan.Commands) == 0 {
		return nil
	}
	cloning := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageCloning})
	defer cloning.End()
	return executeSetupPlan(sessionID, plan, executor)
}

func provisionTargetCreationPlan(plan *core.CommandPlan, target *core.TargetsTargetTemplate, executor core.CommandExecutor, cleanup func([]core.CommandOutput) (string, bool), discover func([]core.CommandOutput) (core.TargetLocator, error)) (core.TargetLocator, core.CommandPlan, error) {
	creation, remainder, ok := plan.SplitAtTargetCreation()
	if !ok {
		// Nothing this plan runs can leave a target behind, so its commands
		// must still finish before the locator is usable.
		outputs, err := targets.WithImageReady(target, executor, func() ([]core.CommandOutput, error) {
			return plan.ExecuteConcurrent(executor)
		})
		if err != nil {
			return nil, core.CommandPlan{}, err
		}
		locator, err := discover(outputs)
		if err != nil {
			return nil, core.CommandPlan{}, err
		}
		return locator, core.CommandPlan{Description: plan.Description, Commands: []core.CommandSpec{}}, nil
	}
	// Creating the container is what downloads the image on Docker and Apple's
	// engine, so a background download of the same image must finish first.
	// A Podman launch that only needs an image already on the host shares it
	// with other launches and downloads only when it is absent (see
	// `with_image_for_launch`).
	outputs, err := targets.WithImageForLaunch(target, executor, func(gate targets.LaunchImageGate) (targets.CreationAttempt[[]core.CommandOutput], error) {
		return executeCreationAttempt(&creation, gate, executor)
	})
	if err != nil {
		return nil, core.CommandPlan{}, err
	}
	locator, err := discover(outputs)
	if err != nil {
		if note, ok := cleanup(outputs); ok {
			err = fmt.Errorf("%s: %w", note, err)
		}
		return nil, core.CommandPlan{}, err
	}
	return locator, remainder, nil
}

// Run the creation commands once. Under an exclusive gate the creation may
// download the image, and its commands run as the plan orders them. Under a
// shared gate the creation is Podman's single `run` script (which has no
// parallel group), and a script that found the image absent reports it as
// [`CreationAttempt::ImageMissing`] instead of failing.
func executeCreationAttempt(creation *core.CommandPlan, gate targets.LaunchImageGate, executor core.CommandExecutor) (targets.CreationAttempt[[]core.CommandOutput], error) {
	if gate == targets.LaunchImageGateExclusive {
		outputs, err := creation.ExecuteConcurrent(executor)
		if err != nil {
			return targets.CreationAttempt[[]core.CommandOutput]{}, err
		}
		return targets.CreationCreated(outputs), nil
	}
	outputs := make([]core.CommandOutput, 0, len(creation.Commands))
	for index := range creation.Commands {
		command := &creation.Commands[index]
		output, err := executor.Execute(command)
		if err != nil {
			return targets.CreationAttempt[[]core.CommandOutput]{}, err
		}
		if gate == targets.LaunchImageGateSharedPullOnMiss && targets.ImageIsMissing(&output) {
			return targets.CreationImageMissing[[]core.CommandOutput](), nil
		}
		checked, err := core.CheckedCommandOutput(command, output)
		if err != nil {
			return targets.CreationAttempt[[]core.CommandOutput]{}, err
		}
		outputs = append(outputs, checked)
	}
	return targets.CreationCreated(outputs), nil
}

//sumtype:decl
type nitroBuildCache interface{ isNitroBuildCache() }

type nitroBuildCacheDisabled struct{}

type nitroBuildCacheGuestLocal struct{}

type nitroBuildCacheRemote struct {
	value targets.NitroMbxRemote
}

func (nitroBuildCacheDisabled) isNitroBuildCache()   {}
func (nitroBuildCacheGuestLocal) isNitroBuildCache() {}
func (nitroBuildCacheRemote) isNitroBuildCache()     {}

// Resolve the guest's cache placement from the fused target and accepted bundle.
func provisioningNitroBuildCache(template core.TargetTemplate, bundle *core.ProjectBundle) (nitroBuildCache, error) {
	nitro, ok := template.(core.TargetTemplateSshNitro)
	if !ok {
		return nitroBuildCacheDisabled{}, nil
	}
	cache := nitro.ContainerTemplate.BuildCache
	if cache == nil {
		return nitroBuildCacheGuestLocal{}, nil
	}
	if cache.Enabled != nil && !*cache.Enabled {
		return nitroBuildCacheDisabled{}, nil
	}
	if cache.Remote == nil || bundle == nil {
		return nitroBuildCacheGuestLocal{}, nil
	}
	namespaces, err := bundle.MbxNamespaces()
	if err != nil {
		return nil, err
	}
	if len(namespaces) == 0 {
		return nitroBuildCacheGuestLocal{}, nil
	}
	return nitroBuildCacheRemote{value: targets.NitroMbxRemote{
		URL:        *cache.Remote,
		Region:     cache.RemoteRegion,
		Budget:     cache.MaxTotalSize,
		Namespaces: namespaces,
	}}, nil
}

// Drop host directories from the runtime mounts for a Firecracker guest.
func dropNitroHostDirectories(target *core.TargetsTargetTemplate, mounts *[]core.AdditionalMount) []l10n.Message {
	if target.Kind != core.TargetsTargetTemplateSshNitro {
		return []l10n.Message{}
	}
	notices := []l10n.Message{}
	if len(*mounts) != 0 {
		sources := make([]string, len(*mounts))
		for index, mount := range *mounts {
			sources[index] = mount.Source
		}
		*mounts = nil
		notices = append(notices, l10n.Msg("Nitro sandboxes cannot attach host directories, so this session starts without %s. Copy what it needs into the workspace, or use a Podman target.", strings.Join(sources, ", ")))
	}
	return notices
}

// Attach read-only whatever the selected container overlay cannot hold, and
// say so.
//
// The filesystem is probed on the host that runs the container, because that
// is where the overlay would be built. A probe that cannot answer leaves the
// overlay alone: a failed probe is no evidence of an unsupported filesystem,
// and refusing to provision over one would cost the user their session.
func enforceOverlayCapableMounts(target *core.TargetsTargetTemplate, mounts []core.AdditionalMount, executor core.CommandExecutor) []l10n.Message {
	var overlaid []string
	for _, mount := range mounts {
		if mount.Access == core.MountAccessCow {
			overlaid = append(overlaid, mount.Source)
		}
	}
	reasons, err := targets.OverlayReadOnlyReasons(target, overlaid, executor)
	if err != nil {
		slog.Warn("could not determine attachment overlay support; preserving overlay mounts", "error", alternateErrorText(err))
		return []l10n.Message{l10n.Msg("Could not determine overlay support for the attached directories, so they keep the copy-on-write overlay: %s", alternateErrorText(err))}
	}
	notices := []l10n.Message{}
	position := 0
	for index := range mounts {
		mount := &mounts[index]
		if mount.Access != core.MountAccessCow {
			continue
		}
		if position >= len(reasons) {
			break
		}
		reason := reasons[position]
		position++
		if reason == nil {
			continue
		}
		mount.Access = mount.Access.WithoutOverlay()
		notices = append(notices, l10n.Msg("Mounted %s read-only: %s.", mount.Source, *reason))
	}
	return notices
}

// Drop limits the destination engine cannot enforce for this creation.
func enforceCgroupCapableLimits(target *core.TargetsTargetTemplate, preflight *targets.CgroupCapabilities, executor core.CommandExecutor) {
	host, _, ok := target.ImageHost()
	if !ok {
		return
	}
	switch target.Kind {
	case core.TargetsTargetTemplateLocalPodman, core.TargetsTargetTemplateLocalDocker,
		core.TargetsTargetTemplateSshPodman, core.TargetsTargetTemplateSshDocker:
	default:
		return
	}
	args := target.Container.ExtraRunArgs
	dropped := targets.UnenforceableContainerLimits(
		&host,
		preflight,
		func(limit targets.CgroupLimit) bool { return limit.IsRequestedBy(args) },
		executor,
	)
	kept := make([]string, 0, len(args))
	for _, arg := range args {
		discard := false
		for _, limit := range dropped {
			if strings.HasPrefix(arg, limit.RunFlagPrefix()) {
				discard = true
				break
			}
		}
		if !discard {
			kept = append(kept, arg)
		}
	}
	target.Container.ExtraRunArgs = kept
}

// Reports every command an installer issues as one launch stage, so progress
// stays accurate without threading the stage through each `CommandSpec`.
// A command that already names a stage keeps it.
//
// The stage is reported as started when the executor is made and finished by
// End (Rust: the guard drops with the executor); every user calls End on every
// path, usually with defer.
type stagedExecutor[E core.CommandExecutor] struct {
	core.CommandExecutorDefaults
	inner E
	stage core.ProvisionStage
	guard *core.ProvisionStageGuard
}

// Rust: `StagedExecutor::new`.
func newStagedExecutor[E core.CommandExecutor](inner E, stage core.ProvisionStage) stagedExecutor[E] {
	return stagedExecutor[E]{
		inner: inner,
		stage: stage,
		guard: core.NewProvisionStageGuard(inner, stage),
	}
}

// End reports the stage as finished (Rust: dropping the executor).
func (s *stagedExecutor[E]) End() {
	s.guard.End()
}

func (s *stagedExecutor[E]) staged(command *core.CommandSpec) core.CommandSpec {
	if command.Stage != nil {
		return *command
	}
	return command.WithStage(s.stage)
}

// Rust: `CommandExecutor::execute_to_file`.
func (s *stagedExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	staged := s.staged(command)
	return core.ExecuteCommandToFile(s.inner, &staged, output)
}

// Rust: `CommandExecutor::pause_deadline`.
func (s *stagedExecutor[E]) PauseDeadline() *core.DeadlinePause {
	return s.inner.PauseDeadline()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (s *stagedExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	return s.inner.CancellationRequestedWithoutDeadline()
}

// Rust: `CommandExecutor::execute`.
func (s *stagedExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	staged := s.staged(command)
	return s.inner.Execute(&staged)
}

// The trait defaults: cleanup runs the staged `execute`.
func (s *stagedExecutor[E]) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return s.Execute(command)
}

func (s *stagedExecutor[E]) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return s.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::cancellation_requested`.
func (s *stagedExecutor[E]) CancellationRequested() bool {
	return s.inner.CancellationRequested()
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (s *stagedExecutor[E]) ShutdownInterrupted() bool {
	return s.inner.ShutdownInterrupted()
}

func (s *stagedExecutor[E]) HoldsUpgradeAdmission() bool {
	return s.inner.HoldsUpgradeAdmission()
}

// Rust: `CommandExecutor::stage_started`.
func (s *stagedExecutor[E]) StageStarted(stage core.ProvisionStage) {
	s.inner.StageStarted(stage)
}

// Rust: `CommandExecutor::stage_finished`.
func (s *stagedExecutor[E]) StageFinished(stage core.ProvisionStage) {
	s.inner.StageFinished(stage)
}

// Rust: `CommandExecutor::notify_notice`.
func (s *stagedExecutor[E]) NotifyNotice(notice l10n.Message) {
	s.inner.NotifyNotice(notice)
}

func (s *stagedExecutor[E]) ReportSessionNotice(notice core.SessionNotice) {
	notice.ReportTo(s.inner)
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (s *stagedExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	staged := s.staged(command)
	return s.inner.ExecuteWithStdin(&staged, input)
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (s *stagedExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	staged := s.staged(command)
	return s.inner.ExecuteWithoutDeadline(&staged)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (s *stagedExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	staged := s.staged(command)
	return s.inner.ExecuteWithStdinWithoutDeadline(&staged, input)
}

func executeCheckedWithStdin(executor core.CommandExecutor, command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	output, err := executor.ExecuteWithStdin(command, input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if output.Status != 0 {
		return core.CommandOutput{}, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, core.LossyUTF8(output.Stderr))
	}
	return output, nil
}

func installInheritedGitSettings(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string) error {
	settings := map[string]string{}
	if inheritsControllerGitSettings(locator) {
		controller, err := sessionruntime.ControllerGitSettings()
		if err != nil {
			return err
		}
		settings = controller
	}
	commands, err := inheritedGitSettingCommands(locator, sessionID, settings)
	if err != nil {
		return err
	}
	for _, command := range commands {
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return err
		}
	}
	return nil
}

func inheritsControllerGitSettings(locator *core.TargetsTargetLocator) bool {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		return false
	default:
		return true
	}
}

func inheritedGitSettingCommands(locator *core.TargetsTargetLocator, sessionID string, settings map[string]string) ([]core.CommandSpec, error) {
	if locator.Kind == core.TargetsTargetLocatorSshBare || locator.Kind == core.TargetsTargetLocatorSshHostBare {
		return []core.CommandSpec{}, nil
	}
	if len(settings) == 0 {
		return []core.CommandSpec{}, nil
	}
	steps := make([]core.CommandStep, 0, len(settings))
	for _, key := range sortedKeys(settings) {
		steps = append(steps, core.NewCommandStep(
			"inherit Git setting "+key,
			[]string{"git", "config", "--global", "--replace-all", "--", key, settings[key]},
		))
	}
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		locator,
		sessionID,
		core.InEnglishAt(locator, core.StepScript(steps)),
		"inherit session Git settings",
	)
	if err != nil {
		return nil, err
	}
	return []core.CommandSpec{command}, nil
}
