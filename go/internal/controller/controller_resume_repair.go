// Port of mj-controller/src/controller/resume/repair.rs.

// Resume never restores an archive over a retained environment.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Receipt keys contain paths and punctuation and are not relay command IDs.
// Hash the complete source identity so retries deduplicate the same notice.
func recoveryNoticeID(prefix string, source restoreSourceId) string {
	sum := sha256.Sum256([]byte(restoreSourceIdReceiptKey(source)))
	return prefix + "-" + core.LowerHex(sum[:])
}

// Installation is a completed action under the lifecycle owner, not another
// platform/build probe against a second snapshot of the same target.
type retainedWorker interface{ isRetainedWorker() }

type retainedWorkerLive struct{}

type retainedWorkerMissing struct{}

type retainedWorkerInstalled struct {
	value *string
}

type retainedWorkerReserved struct {
	v0 *core.UpgradeWork
	v1 *string
}

func (retainedWorkerLive) isRetainedWorker()      {}
func (retainedWorkerMissing) isRetainedWorker()   {}
func (retainedWorkerInstalled) isRetainedWorker() {}
func (retainedWorkerReserved) isRetainedWorker()  {}

var repair = workerRestartMessages{Stop: "stop the failed session worker for repair", Replace: "install the worker for repair", Start: "start the repaired session worker", Connect: "reconnect the retained session journal", ProjectMemory: "project memory sync unavailable after repair", NativeSession: "wait for the retained native session"}

// The target kept this session's files but its harness no longer holds the
// native conversation, and no recovery copy can replace it.
//
// The message is the operator's next step; a caller that persists it must
// keep the whole sentence, because retrying Resume cannot make it succeed.
type missingNativeHistoryError struct {
	value string
}

// Rust: `MissingNativeHistoryError::new`.
func newMissingNativeHistoryError(message string) missingNativeHistoryError {
	return missingNativeHistoryError{value: message}
}

// Rust: `Display::fmt`. The receiver is a value so that `errors.As` finds the
// error whether a caller holds it or a pointer to it.
func (m missingNativeHistoryError) Error() string {
	return m.value
}

// Whether `error` says the harness lost this session's native conversation.
// A worker reports it on startup, so it can arrive wrapped in the command or
// lifecycle context that carried it here.
func isMissingNativeHistoryError(errorArg error) bool {
	var missing missingNativeHistoryError
	if errors.As(errorArg, &missing) {
		return true
	}
	// Each layer of the chain on its own, as anyhow's `chain()` yields them.
	for _, cause := range core.ErrorChain(errorArg) {
		if strings.Contains(cause, "has no native history for session ") {
			return true
		}
	}
	return false
}

func harnessDisplayName(controller *Controller, record *core.SessionRecord) string {
	profile, err := controller.Config.NamedProfile(record.LastProfile)
	if err != nil {
		return record.LastProfile
	}
	return profile.Kind.DisplayName()
}

func survivingCheckout(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (string, bool) {
	checkout, err := resumeCheckoutDirectory(controller, sessionID, backend)
	if err != nil {
		return "", false
	}
	return checkout, true
}

func withoutCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator) string {
	harness := harnessDisplayName(controller, record)
	native := ""
	if record.NativeSessionID != nil {
		native = fmt.Sprintf(" (saved native session %s)", *record.NativeSessionID)
	}
	kept := "The session, its Mjolnir transcript, and its checkout were kept untouched"
	if checkout, ok := survivingCheckout(controller, record.ID, backend); ok {
		kept = fmt.Sprintf("The session, its Mjolnir transcript, and its checkout at %s were kept untouched", checkout)
	}
	return fmt.Sprintf("The %s native history for session %s%s is missing and no recovery "+
		"archive holds it. %s; no blank conversation was started under this session. Read the "+
		"transcript with `mj transcript --session %[2]s` (or `mj-memory`), export work with "+
		"`mj diff --session %[2]s`, `mj export --session %[2]s`, or `mj fetch "+
		"--session %[2]s`, then start a fresh session with `mj new`; run `mj destroy "+
		"--session %[2]s` only after verifying the replacement.",
		harness, record.ID, native, kept)
}

func mismatchedCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator, archivedNative string) string {
	harness := harnessDisplayName(controller, record)
	expected := "none"
	if record.NativeSessionID != nil {
		expected = *record.NativeSessionID
	}
	kept := "Current files, its Mjolnir transcript, and children were kept untouched"
	if checkout, ok := survivingCheckout(controller, record.ID, backend); ok {
		kept = fmt.Sprintf("Current files, its Mjolnir transcript, and children were kept untouched, including the "+
			"checkout at %s", checkout)
	}
	return fmt.Sprintf("The recovery archive holds %s native session %s, but session "+
		"%s expects native session %s. %s. Supply a matching recovery "+
		"archive, or read the transcript with `mj transcript --session %[3]s`, export work "+
		"with `mj export --session %[3]s`, start a fresh session with `mj new`, and run `mj "+
		"destroy --session %[3]s` only after verifying the replacement.",
		harness, archivedNative, record.ID, expected, kept)
}

// Release a dispatch hold that no fenced Move owns, after a Move or a
// settled failure left it behind. A hold whose record is missing or settled
// is dropped; a started hold no Move names stays for its real owner.
func releaseOrphanedInPlaceHold(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession) (bool, error) {
	snapshot, err := relay.Sync(ctx)
	if err != nil {
		return false, err
	}
	operational := snapshot.Operational.Get()
	hold, storeID := operational.InPlaceMoveHold, operational.StoreID
	if hold == nil || storeID == nil {
		return false, nil
	}
	if relay.ProtocolVersion() < core.RelayInPlaceMoveProtocol {
		return false, nil
	}
	currentMove, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return false, err
	}
	action := core.ClassifyOrphanedInPlaceMoveHold(hold, currentMove)
	switch action.Kind {
	case core.OrphanedInPlaceMoveHoldRelease:
		if err := relay.ReleaseInPlaceMoveDispatchChecked(ctx, action.OperationID, *storeID, action.ExpectedHarnessRestarted); err != nil {
			return false, fmt.Errorf("release settled in-place Move dispatch hold during repair: %w", err)
		}
		return true, nil
	case core.OrphanedInPlaceMoveHoldKeepUnsettled:
		slog.Warn("keeping an in-place Move dispatch hold whose reload took effect; no active Move can settle it",
			"session_id", sessionID, "operation_id", action.OperationID,
			"reload_phase", hold.ReloadPhase, "harness_restarted", hold.HarnessRestarted)
		return false, nil
	default:
		// OwnedByActiveMove
		return false, nil
	}
}

// Reopen the worker's sub-agent queue after a Move left it closed. An older
// worker started without the queue answers `InvalidRequest`; there is no gate
// to reopen, so that answer is success.
func reopenSubagentAdmissionForRepair(ctx context.Context, relay *sessionruntime.StandaloneSession) error {
	err := relay.SetSubagentAdmission(ctx, true)
	var rejected *sessionruntime.RelayRejected
	if errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidRequest {
		return nil
	}
	return err
}

// Whether this repaired relay exposes the sub-agent request queue and can
// reopen it.
func (c *Controller) repairCanReopenSubagentAdmission(sessionID string, relay *sessionruntime.StandaloneSession) bool {
	return c.SourceHasRequestQueue(sessionID) &&
		!relay.OperationalState().CheckpointOnly &&
		core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: true}, relay.ProtocolVersion())
}

// Reconcile one in-place Move against a retained worker before publishing
// it as ready. Resume is the person's explicit repair, so it settles what
// the Move left behind instead of leaving a fence no lifecycle owns.
func (c *Controller) reconcileInPlaceMoveForRepair(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession, executor core.CommandExecutor) (core.ManagedSessionSnapshot, error) {
	// A missing Move row still owns cleanup: an orphaned hold can outlive
	// its record, and Resume must not publish a session whose queue is
	// blocked by one.
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return core.ManagedSessionSnapshot{}, err
	}
	releaseSettledHold := func() error {
		released, err := releaseOrphanedInPlaceHold(ctx, sessionID, relay)
		if err != nil {
			return err
		}
		if released {
			slog.Info("released a settled in-place Move dispatch hold during repair", "session_id", sessionID)
		}
		return nil
	}
	reopenAdmission := func() error {
		if c.repairCanReopenSubagentAdmission(sessionID, relay) {
			return reopenSubagentAdmissionForRepair(ctx, relay)
		}
		return nil
	}
	switch {
	case operation != nil && operation.InPlace && operation.Phase == core.MovePhaseDispatchReleased:
		// The worker already applied the destination; the release is
		// idempotent and a mismatched store settles rather than refuses.
		if err := c.finishInPlaceDispatchReleasedOnRelay(ctx, operation, relay); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
	case operation != nil && operation.AwaitsWorkerReload():
		// The retained worker still names this Move's hold. Settle a
		// committed reload, a started one, or a recreated store.
		reconciliation, err := c.reconcileInPlaceMoveOnRelay(ctx, operation, relay, executor, core.MovePhaseCancelled)
		if err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
		switch reconciled := reconciliation.(type) {
		case InPlaceMoveReconciliationResolved:
		// The destination is settled in Error; report it so repair
		// never publishes a failed harness as ready.
		case InPlaceMoveReconciliationFailedAfterCommit:
			return core.ManagedSessionSnapshot{}, errors.New(reconciled.Message)
		case InPlaceMoveReconciliationNeedsRepair:
			return core.ManagedSessionSnapshot{}, reconciled.Value
		}
	case operation != nil && operation.InPlace && !operation.IsResolved() &&
		(operation.IsActive() || operation.CancellationRequested):
		// An unfenced active row was cancelled while its source still
		// ran. Its hold, if any, belongs to unrelated worker state, so
		// the row is settled without a release when the source never
		// switched.
		canCancel := false
		if !operation.InPlaceState.DestinationCommitted() {
			_, found, err := c.committedInPlaceLaunch(operation, executor)
			canCancel = err == nil && !found
		}
		if canCancel {
			if err := store.ClearPendingRetiredLogin(sessionID, operation.OperationID); err != nil {
				return core.ManagedSessionSnapshot{}, err
			}
			operation.InPlaceState.AbortFence()
			operation.Phase = core.MovePhaseCancelled
			operation.QueueAdmissionFinished = true
			operation.UpdatedAt = now()
			message := "in-place Move was cancelled before switching to the destination profile"
			operation.Error = &message
			if err := c.saveInPlaceMoveOutcome(operation); err != nil {
				return core.ManagedSessionSnapshot{}, err
			}
		} else if err := releaseSettledHold(); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
		if err := reopenAdmission(); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
	default:
		if err := releaseSettledHold(); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
		if err := reopenAdmission(); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
	}
	return relay.Sync(ctx)
}

func (c *Controller) repairExistingEnvironment(ctx context.Context, sessionID string, workerState retainedWorker, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	var swapAdmission *core.UpgradeWork
	if reserved, ok := workerState.(retainedWorkerReserved); ok {
		workerState = retainedWorkerInstalled{value: reserved.v1}
		swapAdmission = reserved.v0
	}
	// Dropping the reservation gives it up in Rust, on every exit from the
	// repair; a restart that took it releases it itself, and a second release
	// does nothing.
	reservation := swapAdmission
	defer reservation.Release()
	executor.NotifyNotice("Resuming in the existing environment; current files and sub-agents are kept.")
	result, err := func() (core.MaterializedSession, error) {
		// A reload that committed before its harness failed names the
		// destination profile. Settle it, or apply the committed
		// destination, before staging a replacement worker from the
		// profile files, which would otherwise start the old source
		// account. Reading disk state must not fail silently here: an
		// unknown committed destination must never be overwritten with
		// source credentials.
		operation, err := store.LoadMoveOperation(sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if operation != nil && operation.AwaitsWorkerReload() {
			failure, failed, err := c.committedInPlaceFailure(operation, executor)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if failed {
				if err := c.settleInPlaceReloadFailure(operation, failure); err != nil {
					return core.MaterializedSession{}, err
				}
			} else if !operation.InPlaceState.DestinationCommitted() {
				launch, committed, err := c.committedInPlaceLaunch(operation, executor)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if committed {
					// The destination harness started before its worker died.
					// Its launch is the durable record that the switch
					// committed; apply it before touching the source files.
					if err := c.applyInPlaceDestination(operation); err != nil {
						return core.MaterializedSession{}, err
					}
					session := c.State.Sessions.GetMut(sessionID)
					if session == nil {
						return core.MaterializedSession{}, errors.New("Move session missing")
					}
					session.StagedAwsProfile = nil
					if profile, ok := launch.Environment["AWS_PROFILE"]; ok {
						session.StagedAwsProfile = &profile
					}
					if err := store.SaveResumedSession(session, nil); err != nil {
						return core.MaterializedSession{}, err
					}
					continuity, err := c.moveNativeContinuity(operation)
					if err != nil {
						return core.MaterializedSession{}, err
					}
					if continuity {
						// Same-harness repair resumes the destination directly.
						// Record the commit durably so a crash or a recreated
						// journal cannot regress to the source.
						operation.InPlaceState.MarkHandoffComplete()
					} else {
						// A cross-harness prompt handoff is still owed on the
						// restarted relay. Persist that the destination
						// committed before worker files (including
						// launch.json) are replaced, so a crash or recreated
						// journal cannot lose the handoff.
						operation.InPlaceState.MarkDestinationCommitted()
					}
					operation.UpdatedAt = now()
					if err := store.SaveMoveOperation(operation); err != nil {
						return core.MaterializedSession{}, err
					}
				}
			}
		}
		// Preparation and journal replay can resume from this retained
		// placement after daemon handoff; they must not hold admission.
		if err := executor.BeginResumableWork(); err != nil {
			return core.MaterializedSession{}, err
		}
		backend, root, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if len(plan.Commands) == 0 {
			return core.MaterializedSession{}, errors.New("missing reconnect command")
		}
		reconnect := plan.Commands[0]
		discardQueuedPrompts := func() (*string, error) {
			if !discardQueue {
				return nil, nil
			}
			commandID, err := core.NewCommandID("resume-clear-queue")
			if err != nil {
				return nil, err
			}
			return &commandID, nil
		}
		var attached *sessionruntime.StandaloneSession
		if _, live := workerState.(retainedWorkerLive); live {
			// A lost handshake cannot prove death. Only the worker's terminal
			// preparation failure permits replacing an otherwise live worker:
			// that boot has no coordinator and can never dispatch ACP work.
			discard, err := discardQueuedPrompts()
			if err != nil {
				return core.MaterializedSession{}, err
			}
			observed, err := c.observeStartedWorker(ctx, sessionID, executor, installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           root,
				Reconnect:            &reconnect,
				Launch:               nil,
				Prepared:             true,
				DiscardQueuedPrompts: discard,
				StagedAwsProfile:     nil,
				SwapAdmission:        nil,
				Messages:             &repair,
			})
			var preparationFailure sessiontypes.HarnessPreparationFailure
			switch {
			case err == nil:
				attached = &observed
			case errors.As(err, &preparationFailure):
				executor.NotifyNotice(fmt.Sprintf(
					"The existing worker's harness preparation failed: %s. Restarting that worker in the same environment.",
					workerstaging.FailureLine(err)))
				intent, err := store.LoadWorkerRestart(sessionID)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if intent != nil && reflect.DeepEqual(c.State.Sessions.Index(sessionID).Target, intent.Target) {
					if err := store.FinishWorkerRestart(ctx, sessionID, intent.OperationID); err != nil {
						return core.MaterializedSession{}, err
					}
				}
			default:
				return core.MaterializedSession{}, err
			}
		}
		if attached == nil && c.State.Sessions.Index(sessionID).NativeSessionID != nil {
			profile, err := c.Config.NamedProfile(c.State.Sessions.Index(sessionID).LastProfile)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			native := targets.TargetProfileHome(&backend, sessionID, &profile)
			available, err := directoryAvailable(&backend, native, executor)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if !available {
				if err := executor.EndResumableWork("recover missing parent native history"); err != nil {
					return core.MaterializedSession{}, err
				}
				if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, root); err != nil {
					return core.MaterializedSession{}, err
				}
				return c.recoverMissingParentData(ctx, sessionID, discardQueue, executor)
			}
		}
		relay := attached
		if relay == nil {
			// A worker that is not running starts from the profile files
			// its environment kept, whose login is the one it held when it
			// stopped; a renewal since then revoked it. Stage the profile
			// again so the worker starts with the current login, as every
			// other start path does. An installed worker had its files
			// staged just before, and a reserved swap replaces a worker
			// that was receiving pushes.
			installed, isInstalled := workerState.(retainedWorkerInstalled)
			var staged *string
			if isInstalled {
				if installed.value != nil {
					value := *installed.value
					staged = &value
				}
			} else {
				prepared, err := c.prepareWorkerFilesFor(
					ctx,
					sessionID,
					&backend,
					root,
					executor,
					workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationRefreshProfileOnly},
					workerstaging.LaunchHistoryStored{},
				)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				staged = prepared.AwsProfile
			}
			state := c.State
			state.Sessions.GetMut(sessionID).StagedAwsProfile = staged
			launch, err := workerlaunch.CurrentWorkerLaunchConfig(&c.Config, &state, sessionID, &backend)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if !isInstalled {
				worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if err := workerstaging.PrepareManagedHarnessForUpgrade(executor, &backend, sessionID, worker, &launch); err != nil {
					return core.MaterializedSession{}, err
				}
			}
			discard, err := discardQueuedPrompts()
			if err != nil {
				return core.MaterializedSession{}, err
			}
			// The restart gives the reservation up; nothing else holds it.
			taken := swapAdmission
			swapAdmission = nil
			restarted, err := c.restartWorkerWithInstalledBinary(ctx, sessionID, executor, installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           root,
				Reconnect:            &reconnect,
				Launch:               &launch,
				Prepared:             isInstalled,
				DiscardQueuedPrompts: discard,
				StagedAwsProfile:     &staged,
				SwapAdmission:        taken,
				Messages:             &repair,
			})
			if err != nil {
				return core.MaterializedSession{}, err
			}
			relay = &restarted
		}
		// The connection is dropped, and so closed, when the repair ends.
		defer relay.Close()
		if err := executor.EndResumableWork("resume repair publication"); err != nil {
			return core.MaterializedSession{}, err
		}
		snapshot, err := c.reconcileInPlaceMoveForRepair(ctx, sessionID, relay, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		var nativeSessionID *string
		if native := relay.OperationalState().NativeSessionID; native != nil {
			value := *native
			nativeSessionID = &value
		}
		if err := c.MarkWorkerConnected(ctx, sessionID, nativeSessionID); err != nil {
			return core.MaterializedSession{}, err
		}
		intent, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if intent != nil && reflect.DeepEqual(c.State.Sessions.Index(sessionID).Target, intent.Target) {
			if err := store.FinishWorkerRestart(ctx, sessionID, intent.OperationID); err != nil {
				return core.MaterializedSession{}, err
			}
		}
		notice, err := c.finishParentRecoveryNotice(ctx, sessionID, &backend, root, discardQueue, executor, relay)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if notice {
			refreshed, err := relay.Sync(ctx)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			return refreshed.Materialized, nil
		}
		return snapshot.Materialized, nil
	}()
	if err != nil {
		// A harness that failed after its reload committed is a settled
		// destination failure, not an unreachable target: keep its exact
		// failure instead of the generic retry wrapper.
		settledReloadFailure := false
		if operation, loadErr := store.LoadMoveOperation(sessionID); loadErr == nil && operation != nil {
			settledReloadFailure = operation.InPlace &&
				operation.Phase == core.MovePhaseFailed &&
				!operation.InPlaceState.IsFenced()
		}
		record := c.State.Sessions.GetMut(sessionID)
		if record == nil {
			return core.MaterializedSession{}, errors.New("repair session disappeared")
		}
		record.State = core.SessionStateError
		record.UpdatedAt = now()
		var lastError string
		switch {
		case isMissingNativeHistoryError(err):
			// Resume cannot repair a conversation the harness no longer
			// has. Keep the whole operator instruction, not the generic
			// retry wrapper that promises a retry would work.
			lastError = workerstaging.FailureLine(err)
		case settledReloadFailure:
			lastError = alternateErrorText(err)
		default:
			lastError = fmt.Sprintf("Resume repair failed: %s. The environment was kept. Retry Resume when the target is reachable.", alternateErrorText(err))
		}
		record.LastError = &lastError
		if saveErr := store.SaveLifecycleSession(record); saveErr != nil {
			return core.MaterializedSession{}, saveErr
		}
	}
	return result, err
}

// Record a missing-native-history refusal before its caller returns it,
// so `mj sessions`, the TUI, and Web show the operator instruction even
// when the error stops here.
//
// The first result is the refusal to return; the second is a failure to
// record it (Rust: `Result<anyhow::Error>`).
func (c *Controller) persistMissingNativeHistory(sessionID string, message string) (error, error) {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	record.State = core.SessionStateError
	record.UpdatedAt = now()
	lastError := message
	record.LastError = &lastError
	if err := store.SaveLifecycleSession(record); err != nil {
		return nil, err
	}
	return newMissingNativeHistoryError(message), nil
}

func (c *Controller) recoverMissingParentData(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	record := *c.State.Sessions.Index(sessionID)
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	selection, err := selectRestoreSource(&record, &c.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	source := selection.Source
	_, noSource := source.(restoreSourceNone)
	if noSource && len(selection.Failures) != 0 {
		return core.MaterializedSession{}, fmt.Errorf("no recovery copy verifies: %s", strings.Join(selection.Failures, "; "))
	}
	if noSource {
		profile, err := c.Config.NamedProfile(record.LastProfile)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		home := targets.TargetProfileHome(&backend, sessionID, &profile)
		available, err := directoryAvailable(&backend, home, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if available {
			return c.recoverParentRuntimeFromStore(ctx, sessionID, discardQueue, executor)
		}
		message := withoutCheckpointMessage(c, &record, &backend)
		refusal, err := c.persistMissingNativeHistory(sessionID, message)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		return core.MaterializedSession{}, refusal
	}
	// The generated mirror archive is removed when the recovery ends.
	var transient *checkpoint.TransientArchive
	defer func() {
		if transient != nil {
			if err := transient.Close(); err != nil {
				slog.Warn("could not remove the transient mirror archive", "session_id", sessionID, "error", err.Error())
			}
		}
	}()
	var archive verifiedResumeArchive
	switch source := source.(type) {
	case restoreSourceLegacyArchive:
		archive, err = verifyResumeCheckpoint(sessionID, &source.value)
		if err != nil {
			return core.MaterializedSession{}, err
		}
	case restoreSourceMirror:
		generated, err := c.mirrorRepairArchiveSelected(&record, &source.value, false, &selection)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		// Owned from here on, whether or not it verifies.
		transient = &generated
		archiveCheckpoint := core.CheckpointMetadata{
			ArchivePath:   generated.Path,
			Sha256:        generated.Sha256,
			CreatedAt:     source.value.PublishedAt,
			EventFrontier: 0,
		}
		archive, err = verifyResumeCheckpoint(sessionID, &archiveCheckpoint)
		if err != nil {
			return core.MaterializedSession{}, err
		}
	default:
		panic("unreachable: the recovery source was checked above")
	}
	if record.NativeSessionID != nil && *record.NativeSessionID != archive.Manifest.Session.NativeSessionID {
		message := mismatchedCheckpointMessage(c, &record, &backend, archive.Manifest.Session.NativeSessionID)
		refusal, err := c.persistMissingNativeHistory(sessionID, message)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		return core.MaterializedSession{}, refusal
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	output, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if !workerLivenessIsDead(output) {
		return core.MaterializedSession{}, errors.New("Cannot recover parent files while its worker may be live; everything was kept. Retry Resume.")
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	profile, err := c.Config.NamedProfile(record.LastProfile)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	checkout, err := resumeCheckoutDirectory(c, sessionID, &backend)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	checkoutState, err := c.State.Checkout(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	workspace := checkout
	if projectDirectory, ok := checkoutState.ProjectDirectory(); ok {
		parent, hasParent := core.HostPathParent(projectDirectory)
		if !hasParent {
			return core.MaterializedSession{}, errors.New("checkout has no parent")
		}
		workspace = parent
	}
	// Publish the retry input before installing any parent state. The
	// environment probe recognizes it until a worker is ready again.
	mkdir, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&backend,
		sessionID,
		[]string{"mkdir", "-p", root},
		"create missing parent worker root",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, mkdir); err != nil {
		return core.MaterializedSession{}, err
	}
	remoteArchive := root + "/resume-parent-recovery.hel.zip"
	remoteSpec := root + "/resume-parent-recovery.json"
	remoteSource := root + "/resume-parent-recovery-source.json"
	remoteSeed := root + "/resume-parent-current-seed.json"
	queuePolicy := checkpoint.QueueRestorePolicyRestore
	if discardQueue {
		queuePolicy = checkpoint.QueueRestorePolicyDiscard
	}
	checkoutRoot := restoreTargetPath(&backend, checkout)
	spec := checkpoint.CheckpointRestoreSpec{
		ArchivePath:           restoreArchivePath(&backend, archive.ArchivePath, restoreTargetPath(&backend, remoteArchive)),
		WorkspaceRoot:         restoreTargetPath(&backend, workspace),
		ReportRoot:            nil,
		RelayRoot:             restoreTargetPath(&backend, root),
		HarnessHome:           restoreTargetPath(&backend, targets.TargetProfileHome(&backend, sessionID, &profile)),
		RestoreRepositories:   false,
		RestoreNative:         true,
		QueuePolicy:           queuePolicy,
		PrimaryRepositoryRoot: &checkoutRoot,
	}
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return core.MaterializedSession{}, err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged parent recovery files", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	localSource := filepath.Join(staging, "resume-parent-recovery-source.json")
	sourceID := resumeRestoreSourceId(source)
	if sourceID == nil {
		return core.MaterializedSession{}, errors.New("recovery source disappeared")
	}
	sourceBody, err := core.SerdeJSON(restoreSourceIdReceiptKey(sourceID))
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSource, sourceBody, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSource, remoteSource); err != nil {
		return core.MaterializedSession{}, err
	}
	localSpec := filepath.Join(staging, "resume-parent-recovery.json")
	specBody, err := core.SerdeJSON(spec)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSpec, specBody, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSpec, remoteSpec); err != nil {
		return core.MaterializedSession{}, err
	}
	if shouldUploadRestoreArchive(&backend) {
		if err := uploadCheckpointSpec(executor, &backend, sessionID, archive.ArchivePath, remoteArchive); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	// The controller's durable queue/frontier may be newer than the copy.
	// Recover native files from the archive without replaying work already
	// completed since that archive was captured.
	var archivedCanonical *core.CanonicalSessionSnapshot
	if _, legacy := source.(restoreSourceLegacyArchive); legacy {
		archivedCanonical = archive.CanonicalSession
	}
	canonical, lostWakes, err := currentParentProjection(sessionID, archivedCanonical, spec.QueuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	seed, err := checkpoint.RelaySeedForRestore(&canonical, true, spec.QueuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	localSeed := filepath.Join(staging, "current-relay-seed.json")
	seedBody, err := core.SerdeJSON(seed)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSeed, seedBody, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSeed, remoteSeed); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	history := archive.CanonicalSession
	if _, mirror := source.(restoreSourceMirror); mirror {
		history = &canonical
	}
	staged, hasStaged, err := c.prepareWorkerFiles(ctx, sessionID, &backend, root, executor, workerstaging.LaunchHistoryRestored{Snapshot: history})
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var stagedProfile *string
	if hasStaged {
		stagedProfile = &staged
	}
	// Build the argv before SSH/container wrapping. Old workers reject
	// this explicit mode rather than treating it as a whole restore.
	command, err := core.CommandOnLocator(
		core.SshTrafficClassBulk,
		&backend,
		sessionID,
		[]string{
			root + "/hel",
			"worker",
			"restore-checkpoint",
			"--spec",
			remoteSpec,
			"--missing-parent",
			"--relay-seed",
			remoteSeed,
		},
		"recover missing parent checkpoint state",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	restored, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var outcome checkpoint.ParentRecoveryOutcome
	if err := json.Unmarshal(restored.Stdout, &outcome); err != nil {
		return core.MaterializedSession{}, fmt.Errorf("read missing parent recovery result: %w", err)
	}
	reportLostWakes(executor, sessionID, lostWakes)
	if c.State.Sessions.Index(sessionID).NativeSessionID == nil {
		if nativeSessionID, ok := archive.nativeSessionToLoad(true); ok {
			c.State.Sessions.GetMut(sessionID).NativeSessionID = &nativeSessionID
			if err := c.persistSessionState(sessionID); err != nil {
				return core.MaterializedSession{}, err
			}
		}
	}
	if err := executor.EndResumableWork("resume recovered parent"); err != nil {
		return core.MaterializedSession{}, err
	}
	return c.repairExistingEnvironment(ctx, sessionID, retainedWorkerInstalled{value: stagedProfile}, discardQueue, executor)
}

func (c *Controller) finishParentRecoveryNotice(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, root string, discardQueue bool, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession) (bool, error) {
	recorded := false
	for {
		recovery := workerstaging.WorkerRecoveryCommand(backend, root)
		output, err := executor.Execute(&recovery)
		if err != nil {
			return false, err
		}
		if output.Status != 0 {
			return false, errors.New("could not finish recovery receipt; retry Resume")
		}
		kind := strings.TrimSpace(string(output.Stdout))
		var filename, prefix string
		switch kind {
		case "partial":
			filename, prefix = "resume-parent-recovery.json", "resume-parent-recovery"
		case "checkout-partial":
			filename, prefix = "resume-checkout-recovery.json", "resume-checkout-recovery"
		default:
			return recorded, nil
		}
		session := c.State.Sessions.Index(sessionID)
		recordCheckpoint := session.Checkpoint
		var parentSource restoreSource
		if kind == "partial" {
			selection, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
			if err != nil {
				return false, err
			}
			parentSource, err = selection.intoSource()
			if err != nil {
				return false, err
			}
		}
		parentMirror, isMirror := parentSource.(restoreSourceMirror)
		if isMirror {
			command, err := core.CommandOnLocator(
				core.SshTrafficClassControl,
				backend,
				sessionID,
				[]string{"cat", root + "/resume-parent-recovery-source.json"},
				"read parent recovery source receipt",
			)
			if err != nil {
				return false, err
			}
			stored, err := targets.ExecuteChecked(executor, command)
			if err != nil {
				return false, err
			}
			var receipt string
			if err := json.Unmarshal(stored.Stdout, &receipt); err != nil {
				return false, err
			}
			sourceID := resumeRestoreSourceId(parentSource)
			if sourceID == nil || restoreSourceIdReceiptKey(sourceID) != receipt {
				return false, errors.New("the session's checkpoint changed; run Resume again")
			}
		}
		var checkoutSelection *restoreSelection
		if kind == "checkout-partial" {
			selection, err := selectRestoreSource(session, &c.Config, restoreScopeGitOnly, nil)
			if err != nil {
				return false, err
			}
			checkoutSelection = &selection
		}
		if checkoutSelection != nil {
			if _, none := checkoutSelection.Source.(restoreSourceNone); none && len(checkoutSelection.Failures) != 0 {
				return false, fmt.Errorf("no recovery copy verifies: %s", strings.Join(checkoutSelection.Failures, "; "))
			}
		}
		var checkoutSource restoreSource
		if checkoutSelection != nil {
			checkoutSource = checkoutSelection.Source
		}
		var seed *core.RestoredRelaySeed
		if kind == "partial" {
			command, err := core.CommandOnLocator(
				core.SshTrafficClassControl,
				backend,
				sessionID,
				[]string{"cat", root + "/resume-parent-current-seed.json"},
				"read completed parent recovery queue",
			)
			if err != nil {
				return false, err
			}
			stored, err := targets.ExecuteChecked(executor, command)
			if err != nil {
				return false, err
			}
			var decoded core.RestoredRelaySeed
			if err := json.Unmarshal(stored.Stdout, &decoded); err != nil {
				return false, err
			}
			seed = &decoded
			if !discardQueue {
				for _, prompt := range seed.QueuedPrompts {
					if prompt.Kind.Kind != core.CanonicalQueuedCommandKindPrompt {
						continue
					}
					if err := c.noteMissingQueuedAttachments(ctx, sessionID, executor, relay, &prompt); err != nil {
						return false, err
					}
				}
			}
		}
		var text string
		if kind == "partial" {
			switch {
			case isMirror:
				text = fmt.Sprintf("Native history was restored from the recovery copy taken at %s where it was missing; files are current, existing native files and live children were kept.", parentMirror.value.PublishedAt)
			case recordCheckpoint != nil:
				text = fmt.Sprintf("Native history was restored from the recovery copy taken at %s where it was missing; files are current, existing native files and live children were kept.", recordCheckpoint.CreatedAt)
			default:
				text = "The missing parent runtime was rebuilt from durable state; native history, current files and live children were kept."
			}
		} else {
			if checkoutSource == nil {
				return false, errors.New("recovery copy disappeared")
			}
			var createdAt string
			switch source := checkoutSource.(type) {
			case restoreSourceLegacyArchive:
				createdAt = source.value.CreatedAt
			case restoreSourceMirror:
				createdAt = source.value.PublishedAt
			default:
				return false, errors.New("recovery copy disappeared")
			}
			text = fmt.Sprintf("Checkout recovery completed using the recovery copy taken at %s; any current files and parent history were kept.", createdAt)
		}
		if checkoutSelection != nil && len(checkoutSelection.MissingRepositories) != 0 {
			text += fmt.Sprintf(" The recovery copy did not restore these repositories: %s.", strings.Join(checkoutSelection.MissingRepositories, ", "))
		}
		var noticeID string
		switch {
		case checkoutSource != nil:
			sourceID := resumeRestoreSourceId(checkoutSource)
			if sourceID == nil {
				return false, errors.New("recovery copy disappeared")
			}
			noticeID = recoveryNoticeID(prefix, sourceID)
		case isMirror:
			sourceID := resumeRestoreSourceId(parentSource)
			if sourceID == nil {
				return false, errors.New("recovery copy disappeared")
			}
			noticeID = recoveryNoticeID(prefix, sourceID)
		case recordCheckpoint != nil:
			noticeID = prefix + "-" + recordCheckpoint.Sha256
		default:
			if seed == nil {
				return false, errors.New("parent recovery queue disappeared")
			}
			noticeID = "resume-parent-store-" + seed.EventFrontierDigest
		}
		executor.NotifyNotice(text)
		if _, err := relay.Submit(ctx, noticeID, core.RelayCommandRecordNotice{Text: text}); err != nil {
			return false, err
		}
		if kind == "checkout-partial" {
			if err := c.finishCheckoutRecoveryReceipt(sessionID, backend, root, filename, checkoutSource, recordCheckpoint, executor); err != nil {
				return false, err
			}
		}
		finish, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			backend,
			sessionID,
			[]string{"rm", "--", root + "/" + filename},
			"finish recovery receipt",
		)
		if err != nil {
			return false, err
		}
		if _, err := targets.ExecuteChecked(executor, finish); err != nil {
			return false, err
		}
		if kind == "partial" {
			finishSource, err := core.CommandOnLocator(
				core.SshTrafficClassControl,
				backend,
				sessionID,
				[]string{"rm", "-f", "--", root + "/resume-parent-recovery-source.json"},
				"finish parent recovery source receipt",
			)
			if err != nil {
				return false, err
			}
			if _, err := targets.ExecuteChecked(executor, finishSource); err != nil {
				return false, err
			}
		}
		// Each iteration removes its durable retry input. A crash before
		// removal replays the same notice command ID, never another line.
		recorded = true
	}
}

// Tell the relay about a queued prompt whose attachments the recovered
// worker could not recover. This is the attachment half of one iteration of
// `finish_parent_recovery_notice`, split out only so its error returns stay
// plain.
func (c *Controller) noteMissingQueuedAttachments(ctx context.Context, sessionID string, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession, prompt *core.CanonicalQueuedPrompt) error {
	blocks := make([]acp.ContentBlock, 0, len(prompt.Content))
	for _, content := range prompt.Content {
		var block acp.ContentBlock
		if err := json.Unmarshal(content, &block); err != nil {
			return err
		}
		blocks = append(blocks, block)
	}
	images, err := core.References(blocks)
	if err != nil {
		return err
	}
	files, err := core.FileReferences(blocks)
	if err != nil {
		return err
	}
	imagePresence, _, err := relay.Client.AttachmentPresence(ctx, images, nil)
	if err != nil {
		return err
	}
	missing := slices.Contains(imagePresence, false)
	attachmentKind := "image"
	if len(files) != 0 {
		attachmentKind = "attachment"
	}
	for i := range files {
		if err := relay.EnsureFileAttachment(ctx, &files[i]); err != nil {
			slog.Warn("could not recover queued file attachment",
				"session_id", sessionID, "attachment", files[i].Sha256, "error", err.Error())
			missing = true
		}
	}
	if !missing {
		return nil
	}
	var text string
	if attachmentKind == "image" {
		text = fmt.Sprintf("Queued prompt %s could not recover its image attachments. Re-send this prompt with its images; its content and references remain in the transcript.", prompt.CommandID)
	} else {
		text = fmt.Sprintf("Queued prompt %s could not recover all its attachments. Re-send this prompt with its attachments; its content and references remain in the transcript.", prompt.CommandID)
	}
	executor.NotifyNotice(text)
	digest := sha256.Sum256([]byte(prompt.CommandID))
	_, err = relay.Submit(ctx, fmt.Sprintf("resume-missing-%s-%s", attachmentKind, core.LowerHex(digest[:])), core.RelayCommandRecordNotice{Text: text})
	return err
}

// The completion of a checkout recovery: check that the staging it names is
// the one this session's recovery made, remove it, and prune the worktree
// registration it left. This is the `kind == "checkout-partial"` half of one
// iteration of `finish_parent_recovery_notice`.
func (c *Controller) finishCheckoutRecoveryReceipt(sessionID string, backend *core.TargetsTargetLocator, root string, filename string, checkoutSource restoreSource, recordCheckpoint *core.CheckpointMetadata, executor core.CommandExecutor) error {
	sourceID := resumeRestoreSourceId(checkoutSource)
	if sourceID == nil {
		return errors.New("recovery copy disappeared")
	}
	receiptKey := restoreSourceIdReceiptKey(sourceID)
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		backend,
		sessionID,
		[]string{"cat", root + "/" + filename},
		"read completed checkout recovery",
	)
	if err != nil {
		return err
	}
	stored, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return err
	}
	var recovery checkpoint.CheckoutRecoverySpec
	if err := json.Unmarshal(stored.Stdout, &recovery); err != nil {
		return err
	}
	stage := stripTildePrefix(recovery.StagingRoot)
	destination := stripTildePrefix(recovery.DestinationCheckout)
	checkoutState, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	expectedRoot := destination
	if worktree := checkoutState.ManagedWorktree(); worktree != nil {
		expectedRoot = worktree.WorktreeRoot
	}
	_, legacyArchive := checkoutSource.(restoreSourceLegacyArchive)
	owned := recovery.Version == 1 &&
		(recovery.CheckpointSha256 == receiptKey ||
			(legacyArchive && recordCheckpoint != nil && recovery.CheckpointSha256 == recordCheckpoint.Sha256)) &&
		sameParent(stage, expectedRoot) &&
		!pathHasParentDir(stage)
	if owned {
		name, hasName := core.HostPathFileName(stage)
		owned = hasName && strings.HasPrefix(name, fmt.Sprintf(".mj-resume-%s-", sessionID))
	}
	if !owned {
		return errors.New("checkout recovery staging ownership changed; keeping it for inspection")
	}
	remove, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		backend,
		sessionID,
		[]string{"rm", "-rf", "--", stage},
		"remove private checkout reconstruction staging",
	)
	if err != nil {
		return err
	}
	if _, err := targets.ExecuteChecked(executor, remove); err != nil {
		return err
	}
	// The effective checkout, which a borrowed one resolves to its owner's.
	effective, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	if managed, ok := effective.Effective().(core.CheckoutManagedWorktree); ok {
		worktree := managed.Worktree
		if worktree.Kind.Equal(core.ManagedCheckoutKindWorktree) && core.HostPathEqual(destination, worktree.WorktreeRoot) {
			prune := managedGitCommand(
				core.SshTrafficClassControl,
				worktree.Target,
				worktree.SourceRepository,
				[]string{"worktree", "prune"},
				"prune completed checkout reconstruction registration",
			)
			if _, err := targets.ExecuteChecked(executor, prune); err != nil {
				return err
			}
		}
	}
	return nil
}

// Rust: `Path::strip_prefix("~")`, keeping the path when it has no such
// prefix. A recovery spec written for an SSH target names its paths from the
// target user's home.
func stripTildePrefix(path string) string {
	rest, ok := strings.CutPrefix(path, "~")
	if !ok || (rest != "" && rest[0] != '/') {
		return path
	}
	return strings.TrimLeft(rest, "/")
}

// Rust: `a.parent() == b.parent()` for two paths.
func sameParent(a string, b string) bool {
	left, leftOK := core.HostPathParent(a)
	right, rightOK := core.HostPathParent(b)
	if leftOK != rightOK {
		return false
	}
	return !leftOK || core.HostPathEqual(left, right)
}

// Rust: `path.components().any(|part| part == Component::ParentDir)`.
func pathHasParentDir(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator })
	return slices.Contains(parts, "..")
}

func (c *Controller) recoverMissingCheckout(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor, selection *restoreSelection) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_missing_checkout")
}

// The parent's queue and frontier, from the daemon's projection when it has
// one, with the queued mailbox wakes it could not restore. The projection
// keeps no payload for a queued wake, and the worker that held it is gone:
// take it from the recovery copy when that holds it, and otherwise leave the
// wake out. The caller reports those once its restore has succeeded.
func currentParentProjection(sessionID string, archived *core.CanonicalSessionSnapshot, queuePolicy checkpoint.QueueRestorePolicy) (core.CanonicalSessionSnapshot, []string, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs current_parent_projection")
}

// Tell the person which queued mailbox wakes a recovered parent left out.
func reportLostWakes(executor core.CommandExecutor, sessionID string, lost []string) {
	panic("unported: mj-controller/src/controller/resume/repair.rs report_lost_wakes")
}

func (c *Controller) recoverParentRuntimeFromStore(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_parent_runtime_from_store")
}
