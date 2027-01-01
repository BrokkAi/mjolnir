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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Receipt keys contain paths and punctuation and are not relay command IDs.
// Hash the complete source identity so retries deduplicate the same notice.
func recoveryNoticeID(prefix string, source restoreSourceId) string {
	return recoveryNoticeIDForKey(prefix, restoreSourceIdReceiptKey(source))
}

func recoveryNoticeIDForKey(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return prefix + "-" + core.LowerHex(sum[:])
}

// Installation is a completed action under the lifecycle owner, not another
// platform/build probe against a second snapshot of the same target.
//
//sumtype:decl
type retainedWorker interface{ isRetainedWorker() }

type retainedWorkerLive struct{}

type retainedWorkerMissing struct{}

type retainedWorkerInstalled struct {
	value *workerlaunch.StagedWorkerProfile
}

type retainedWorkerReserved struct {
	swap *core.UpgradeWork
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
// When a structured core.WorkerHarnessStartupFailure is on the chain, classify
// from the recorded failure alone so lower diagnostic layers (such as bridge
// stderr mentioning an earlier failure) cannot reclassify a different startup
// error, including disk exhaustion.
func isMissingNativeHistoryError(errorArg error) bool {
	var missing missingNativeHistoryError
	if errors.As(errorArg, &missing) {
		return true
	}
	var failure core.WorkerHarnessStartupFailure
	if errors.As(errorArg, &failure) {
		return !failure.IsNoSpace() &&
			strings.Contains(failure.Message, "has no native history for session ")
	}
	// Each layer of the chain on its own, as anyhow's `chain()` yields them.
	for _, cause := range core.ErrorChain(errorArg) {
		if strings.Contains(cause, "has no native history for session ") {
			return true
		}
	}
	return false
}

// The harness startup refusal a worker recorded in worker-exit.json, when
// repeating the start would only repeat the refusal, with its text on one
// line. A harness that failed to open for lack of space is not one: it
// restarts once space returns. That is judged by the recorded failure itself,
// as WorkerExitRecord.HarnessFailedToOpen does, because the exit reason
// around it can carry bridge stderr from an earlier, unrelated full disk.
func harnessStartupRefusal(errorArg error) (core.WorkerHarnessStartupFailure, string, bool) {
	var failure core.WorkerHarnessStartupFailure
	if !errors.As(errorArg, &failure) {
		return core.WorkerHarnessStartupFailure{}, "", false
	}
	var kept []string
	for _, line := range rustLines(failure.Message) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	message := strings.Join(kept, " ")
	if message != "" && !failure.IsNoSpace() {
		return failure, message, true
	}
	return core.WorkerHarnessStartupFailure{}, "", false
}

// The worker's own sentence for a refused harness start, without the relay
// transport error (for example a broken pipe) that surfaced it.
func harnessStartupRefusalLine(errorArg error) (string, bool) {
	_, line, ok := harnessStartupRefusal(errorArg)
	return line, ok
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
		"transcript with `%[5]s transcript --session %[2]s` (or `mj-memory`), export work with "+
		"`%[5]s diff --session %[2]s`, `%[5]s export --session %[2]s`, or `%[5]s fetch "+
		"--session %[2]s`, then start a fresh session with `%[5]s new`; run `%[5]s destroy "+
		"--session %[2]s` only after verifying the replacement.",
		harness, record.ID, native, kept, core.MjCommand(""))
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
		"archive, or read the transcript with `%[6]s transcript --session %[3]s`, export work "+
		"with `%[6]s export --session %[3]s`, start a fresh session with `%[6]s new`, and run `%[6]s "+
		"destroy --session %[3]s` only after verifying the replacement.",
		harness, archivedNative, record.ID, expected, kept, core.MjCommand(""))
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
			if err := c.saveInPlaceMoveOutcome(operation, core.NoInPlaceMoveNotice); err != nil {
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

// settleCommittedInPlaceReload records on the session the destination an
// in-place Move's reload committed on disk before its worker stopped, and
// reports whether it changed the session. Resume and container recovery call
// it before they classify the environment or stage worker files, because
// staging replaces the launch settings that prove the commit. A failed read
// is returned, never ignored: an unknown committed destination must not be
// overwritten with the source's credentials.
func (c *Controller) settleCommittedInPlaceReload(sessionID string, executor core.CommandExecutor) (bool, error) {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil || operation == nil || !operation.AwaitsWorkerReload() {
		return false, err
	}
	failure, failed, err := c.committedInPlaceFailure(operation, executor)
	if err != nil {
		return false, err
	}
	if failed {
		return true, c.settleInPlaceReloadFailure(operation, failure)
	}
	if operation.InPlaceState.DestinationCommitted() {
		return false, nil
	}
	launch, committed, err := c.committedInPlaceLaunch(operation, executor)
	if err != nil || !committed {
		return false, err
	}
	// The destination harness started before its worker died. Its launch
	// is the durable record that the switch committed; apply it before
	// touching the source files.
	continuity, err := c.moveNativeContinuity(operation)
	if err != nil {
		return false, err
	}
	previous := *c.State.Sessions.Index(sessionID)
	if err := c.applyInPlaceDestination(operation); err != nil {
		return false, err
	}
	session := c.State.Sessions.GetMut(sessionID)
	if session == nil {
		return false, errors.New("Move session missing")
	}
	launch.WorkerAWS(session.HostOS(&c.Config)).Apply(session)
	if err := c.adoptInPlaceDestination(operation, &previous, continuity); err != nil {
		return false, err
	}
	return true, nil
}

// A live worker needs a hold check only if repair must restart it. It is
// observed before any yield, so a healthy one reconnects with no preparation.
// A durable repair that must restart one yields prep.CheckoutRequest until the
// lifecycle has prepared the replacement, and then restarts it under the
// permit without uploading.
func (c *Controller) repairExistingEnvironment(ctx context.Context, sessionID string, workerState retainedWorker, resume resumeRepair, executor core.CommandExecutor, prep LifecycleWorker, accountHolds AccountHolds) (core.MaterializedSession, error) {
	if prep.Request != nil {
		return core.MaterializedSession{}, prep.Request
	}
	reserved, swapping := workerState.(retainedWorkerReserved)
	swapAdmission := reserved.swap
	// Dropping the reservation gives it up in Rust, on every exit from the
	// repair; a restart that took it releases it itself, and a second release
	// does nothing.
	reservation := swapAdmission
	defer reservation.Release()
	executor.NotifyNotice(l10n.Msg("Resuming in the existing environment; current files and sub-agents are kept."))
	result, err := func() (core.MaterializedSession, error) {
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
			if !resume.discardQueue {
				return nil, nil
			}
			commandID, err := resume.clearQueueID(sessionID)
			if err != nil {
				return nil, err
			}
			return &commandID, nil
		}
		var attached *sessionruntime.StandaloneSession
		// The prepared replacement of a live worker that must restart.
		var liveReplacement *PreparedWorker
		if _, live := workerState.(retainedWorkerLive); live {
			// A lost handshake cannot prove death. Replace a live worker
			// only if it confirms that this boot cannot run a harness.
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
			var restartNotice l10n.Message
			switch {
			case err == nil && observed.OperationalState().CheckpointOnly:
				// A cancelled close can hand off before its worker exits.
				observed.Close()
				restartNotice = l10n.Msg("The existing worker only serves checkpoints. Restarting it with the harness.")
			case err == nil:
				attached = &observed
			case errors.As(err, &preparationFailure):
				restartNotice = l10n.Msg(
					"The existing worker's harness preparation failed: %s. Restarting that worker in the same environment.",
					workerstaging.FailureLine(err))
			default:
				return core.MaterializedSession{}, err
			}
			if attached == nil {
				if err := accountHolds.Refusal(c.State.Sessions.Index(sessionID).LastProfile); err != nil {
					return core.MaterializedSession{}, err
				}
				// A durable Resume replays its intent after a yield, so it
				// requires the full replacement before the restart has any
				// effect: no notice, no restart record, no stop. Callers
				// without a replay (CheckoutRequest nil) restart in place.
				if resume.durable != nil && prep.CheckoutRequest != nil {
					live := prep.forLiveCheckout()
					if err := c.validateLiveCheckoutPrepared(ctx, sessionID, &backend, live); err != nil {
						return core.MaterializedSession{}, err
					}
					liveReplacement = live.Prepared
				}
				executor.NotifyNotice(restartNotice)
				intent, err := store.LoadWorkerRestart(sessionID)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if intent != nil && reflect.DeepEqual(c.State.Sessions.Index(sessionID).Target, intent.Target) {
					if err := store.FinishWorkerRestart(ctx, sessionID, intent.OperationID); err != nil {
						return core.MaterializedSession{}, err
					}
				}
			}
		}
		if attached == nil && c.State.Sessions.Index(sessionID).NativeSessionID != nil {
			profile, err := c.Config.NamedProfile(c.State.Sessions.Index(sessionID).LastProfile)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			native := targets.TargetProfileHome(&backend, sessionID, &profile)
			available, err := workerstaging.DirectoryAvailable(&backend, native, executor)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if !available {
				// Recovery stops this worker instead of swapping it, so a
				// reserved swap ends here. Give it up before waiting for
				// admission: a handoff waits for the swap, and the recovery
				// copy that follows must not hold it.
				swapAdmission.Release()
				swapAdmission = nil
				if err := executor.EndResumableWork("recover missing parent native history"); err != nil {
					return core.MaterializedSession{}, err
				}
				switch {
				case swapping:
					err = prep.Prepared.stopCheckoutParent(executor, root)
				case liveReplacement != nil:
					// The private pin stops the live worker: the installed hel
					// is still the old one, and stopping with it could stage a
					// control worker under the permit.
					err = liveReplacement.stopCheckoutParent(executor, root)
				default:
					err = workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, root)
				}
				if err != nil {
					return core.MaterializedSession{}, err
				}
				return c.recoverMissingParentData(ctx, sessionID, resume, executor, prep)
			}
		}
		relay := attached
		if relay == nil {
			// A worker that is missing or was just installed here is dead,
			// and the container is running again. A reserved swap replaces
			// a live worker, whose stop records are not stale.
			_, missing := workerState.(retainedWorkerMissing)
			_, recovered := workerState.(retainedWorkerInstalled)
			if missing || recovered {
				// Records of an earlier suspend would make the next Suspend
				// of the new worker find that stop's receipt instead of
				// asking for a fresh quiescence; removing them is
				// idempotent, so a retry after a failed start does it again.
				if err := clearSuspendRecordsAtTarget(&backend, sessionID, executor); err != nil {
					return core.MaterializedSession{}, fmt.Errorf("clear the stopped target's suspend records before Resume restarts it: %w", err)
				}
			}
			// A worker that is not running starts from the profile files
			// its environment kept, whose login is the one it held when it
			// stopped; a renewal since then revoked it. Stage the profile
			// again so the worker starts with the current login, as every
			// other start path does. An installed worker had its files
			// staged just before, and a reserved swap replaces a worker
			// that was receiving pushes.
			var launch core.WorkerLaunchConfig
			var settings []byte
			var stagedAWS **string
			var replacement *PreparedWorker
			var refresh func(*installedWorkerRestart) error
			// The launch a staged profile starts: its settings and AWS
			// profile, and the launch the current state describes.
			useStaged := func(staged *workerlaunch.StagedWorkerProfile) error {
				settings, stagedAWS = staged.Settings, &staged.AwsProfile
				state := c.State
				state.Sessions.GetMut(sessionID).StagedAwsProfile = staged.AwsProfile
				var err error
				launch, err = workerlaunch.CurrentWorkerLaunchConfig(&c.Config, &state, sessionID, &backend)
				launch.ResumeDirectory = resume.directoryChange
				return err
			}
			switch {
			case swapping:
				// Like Restart, retain the live profile and its credential pushes.
				replacement = prep.Prepared
				if replacement == nil || replacement.Launch == nil {
					return core.MaterializedSession{}, errors.New("missing checkout replacement")
				}
				session := c.State.Sessions.Index(sessionID)
				launch = *replacement.Launch
				if err := workerlaunch.RequestGoalResume(session, &launch); err != nil {
					return core.MaterializedSession{}, err
				}
			case liveReplacement != nil:
				// The live worker still runs: change none of its files before
				// the restart stops it. Its private pin and mbx are installed
				// after the stop, and only then is the profile restaged.
				replacement = liveReplacement
				refresh = func(restart *installedWorkerRestart) error {
					staged, err := c.prepareWorkerFilesFor(ctx, sessionID, &backend, root, executor, workerstaging.WorkerFilePreparation{
						Kind:                    workerstaging.WorkerFilePreparationRefreshProfile,
						BinaryInstalled:         true,
						CacheInstalled:          true,
						WindowsMemorySeedRunner: liveReplacement.Seed,
						DirectoryChange:         resume.directoryChange,
					}, workerstaging.LaunchHistoryStored{})
					if err != nil {
						return err
					}
					if err := useStaged(&staged); err != nil {
						return err
					}
					restart.Launch, restart.Settings, restart.StagedAwsProfile = &launch, settings, stagedAWS
					return nil
				}
			default:
				var staged *workerlaunch.StagedWorkerProfile
				if installed, ok := workerState.(retainedWorkerInstalled); ok {
					staged = installed.value
				} else {
					staged, err = prep.stage(ctx, c, sessionID, &backend, root, executor, workerstaging.WorkerFilePreparationRefreshProfile, workerstaging.LaunchHistoryStored{}, resume.directoryChange)
					if err != nil {
						return core.MaterializedSession{}, err
					}
				}
				if err := useStaged(staged); err != nil {
					return core.MaterializedSession{}, err
				}
			}
			if !swapping && !recovered && liveReplacement == nil {
				worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if err := workerstaging.PrepareManagedHarnessForResumeRepair(executor, &backend, sessionID, worker, &launch); err != nil {
					return core.MaterializedSession{}, err
				}
				if err := c.prepareLaunchConfig(ctx, sessionID, &backend, &launch, executor); err != nil {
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
			launchBeforeStart := &launch
			if refresh != nil {
				// Refresh stages it after the stop.
				launchBeforeStart = nil
			}
			restarted, err := c.restartWorkerWithInstalledBinary(ctx, sessionID, executor, installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           root,
				Reconnect:            &reconnect,
				Launch:               launchBeforeStart,
				Prepared:             true,
				DiscardQueuedPrompts: discard,
				StagedAwsProfile:     stagedAWS,
				Settings:             settings,
				SwapAdmission:        taken,
				Replacement:          replacement,
				Refresh:              refresh,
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
		if err := c.markWorkerConnected(ctx, sessionID, nativeSessionID, resume.rebindWorkspaceID, resume.connectedSettlement()); err != nil {
			return core.MaterializedSession{}, err
		}
		notice, err := c.finishPublishedRepair(ctx, sessionID, &backend, root, resume.discardQueue, executor, relay)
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
		// A request for the replacement only ends this pass: the lifecycle
		// prepares it and replays the intent, so nothing is recorded.
		if prep.CheckoutRequest != nil && errors.Is(err, prep.CheckoutRequest) {
			return core.MaterializedSession{}, err
		}
		// Checkout recovery settles the whole swap, including admission.
		if reservation != nil {
			return core.MaterializedSession{}, err
		}
		return core.MaterializedSession{}, c.settleRepairFailure(sessionID, executor, err)
	}
	return result, nil
}

// FinishPublishedResume replays only the work after publishing Running.
func (c *Controller) FinishPublishedResume(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) error {
	_, err := store.Run(ctx, sessionID, "finish published resume", executor, func(ctx context.Context) (bool, error) {
		backend, root, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return false, err
		}
		return c.finishPublishedRepair(ctx, sessionID, &backend, root, discardQueue, executor, nil)
	})
	return err
}

func (c *Controller) finishPublishedRepair(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, root string, discardQueue bool, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession) (bool, error) {
	if err := c.finishWorkerRestartIntent(ctx, sessionID); err != nil {
		return false, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return false, err
	}
	notice, noticeErr := c.finishParentRecoveryNotice(ctx, sessionID, backend, root, discardQueue, executor, relay)
	if readmitErr := executor.EndResumableWork("finish published resume"); readmitErr != nil {
		return false, readmitErr
	}
	return notice, noticeErr
}

func (c *Controller) finishWorkerRestartIntent(ctx context.Context, sessionID string) error {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return err
	}
	if intent != nil && reflect.DeepEqual(c.State.Sessions.Index(sessionID).Target, intent.Target) {
		return store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
	}
	return nil
}

// repairInterrupted reports whether a daemon handoff or shutdown stopped the
// repair: not a failure, so nothing is written about it.
func repairInterrupted(executor core.CommandExecutor, err error) bool {
	reason, _ := core.RefusalOf(err)
	code, _ := reason.Code()
	return code == core.HandoffRefusalCode || (executor != nil && executor.ShutdownInterrupted())
}

// Record why Resume repair failed on the session and return the error its
// caller should see, or a failure to record it.
func (c *Controller) settleRepairFailure(sessionID string, executor core.CommandExecutor, errorArg error) error {
	// An interrupted or cancelled repair keeps the session's own reason
	// for the next Resume.
	if repairInterrupted(executor, errorArg) || core.CancellationOnlyError(errorArg) || core.IsPreparationCancelled(errorArg) {
		return errorArg
	}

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
		return errors.New("repair session disappeared")
	}
	record.State = core.SessionStateError
	record.UpdatedAt = now()
	failure, refusal, refused := harnessStartupRefusal(errorArg)
	var lastError string
	returned := errorArg
	switch {
	case isAccountHold(errorArg):
		// The refusal says what to do; a retry needs the account first.
		lastError = alternateErrorText(errorArg)
	case isMissingNativeHistoryError(errorArg):
		// Resume cannot repair a conversation the harness no longer has.
		// Keep the whole operator instruction, not the generic retry
		// wrapper that promises a retry would work. A worker that refused
		// at startup says it in its own words; the broken pipe that
		// surfaced it is not part of that instruction.
		if refused {
			lastError = refusal
			returned = newMissingNativeHistoryError(refusal)
		} else {
			lastError = workerstaging.FailureLine(errorArg)
		}
	case settledReloadFailure:
		lastError = alternateErrorText(errorArg)
	case refused:
		// The worker refused to start this harness; retrying Resume would
		// be refused the same way, so do not promise otherwise.
		message := fmt.Sprintf("Resume repair failed: %s. The environment was kept.", strings.TrimRight(refusal, "."))
		lastError = message
		failure.Message = message
		returned = failure
	default:
		lastError = fmt.Sprintf("Resume repair failed: %s. The environment was kept. Retry Resume when the target is reachable.", alternateErrorText(errorArg))
	}
	record.LastError = &lastError
	if saveErr := store.SaveLifecycleSession(record); saveErr != nil {
		return saveErr
	}
	return returned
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

// foreignNativeHistory reports whether a recovery copy's native history,
// captured under harness and profile, is not the session's to continue: an
// in-place Move left the session without native history, or the session names
// no conversation and its profile does not continue the capturing one (the
// rule Resume applies). Repair then rebuilds the relay from durable state
// instead of restoring that history into the session's home.
func (c *Controller) foreignNativeHistory(record *core.SessionRecord, movedWithoutHistory bool, harness core.HarnessKind, profile string) (bool, error) {
	if movedWithoutHistory {
		return true, nil
	}
	if record.NativeSessionID != nil {
		return false, nil
	}
	continues, err := c.Config.NativeContinuity(harness, profile, record.LastProfile)
	return !continues, err
}

func (c *Controller) recoverMissingParentData(ctx context.Context, sessionID string, resume resumeRepair, executor core.CommandExecutor, prep LifecycleWorker) (core.MaterializedSession, error) {
	record := *c.State.Sessions.Index(sessionID)
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	selection, err := c.parentRecoverySelection(resume, &record)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	source := selection.Source
	// Repair of a retained worker reaches here without Resume's check.
	if err := c.ensureRecoveryCopyOwned(source, sessionID); err != nil {
		return core.MaterializedSession{}, err
	}
	if _, noSource := source.(restoreSourceNone); noSource {
		// A surviving profile directory is not evidence of a conversation.
		// Only probe the home if the worker has a native ID to load.
		if record.NativeSessionID == nil {
			return c.recoverParentRuntimeFromStore(ctx, sessionID, resume, executor, prep, parentRecoveryCopy{}, parentRestartHandoff, selection.Failures.text())
		}
		if resume.directoryChange != nil {
			return c.recoverParentRuntimeFromStore(ctx, sessionID, resume, executor, prep, parentRecoveryCopy{}, parentRestartHandoff, "")
		}
		profile, err := c.Config.NamedProfile(record.LastProfile)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		home := targets.TargetProfileHome(&backend, sessionID, &profile)
		available, err := workerstaging.DirectoryAvailable(&backend, home, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if available {
			return c.recoverParentRuntimeFromStore(ctx, sessionID, resume, executor, prep, parentRecoveryCopy{}, parentRestartNative, "")
		}
		message := withoutCheckpointMessage(c, &record, &backend)
		refusal, err := c.persistMissingNativeHistory(sessionID, message)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		return core.MaterializedSession{}, refusal
	}
	movedWithoutHistory, err := c.movedWithoutNativeHistory(&record)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	// Native mirror and attachment-only archives live for this repair.
	var transient *checkpoint.TransientArchive
	defer func() {
		if transient != nil {
			if err := transient.Close(); err != nil {
				slog.Warn("could not remove the transient repair archive", "session_id", sessionID, "error", err.Error())
			}
		}
	}()
	var archive verifiedResumeArchive
	var archivedNativeSessionID, capturedProfile string
	var capturedHarness core.HarnessKind
	var recovery parentRecoveryCopy
	switch source := source.(type) {
	case restoreSourceLegacyArchive:
		if selection.Archive == nil {
			return core.MaterializedSession{}, errors.New("selected archive was not verified")
		}
		archive = *selection.Archive
		recovery.archived = archive.CanonicalSession
		capturedHarness, capturedProfile = archive.Manifest.Session.HarnessKind, archive.Manifest.Session.ProfileID
		archivedNativeSessionID = archive.Manifest.Session.NativeSessionID
	case restoreSourceMirror:
		recovery.fields = selection.MirrorFields
		capturedHarness, capturedProfile, err = source.value.capturedBy(&record)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		archivedNativeSessionID = mirrorArchiveNativeSessionID(&record, selection.MirrorFields)
	case restoreSourceNone:
		panic("unreachable: the recovery source was checked above")
	}
	foreign, err := c.foreignNativeHistory(&record, movedWithoutHistory, capturedHarness, capturedProfile)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if foreign || resume.directoryChange != nil {
		recovery.openArchive = func(groups []parentAttachmentGroup) (verifiedResumeArchive, error) {
			var attachments verifiedResumeArchive
			var err error
			transient, attachments, err = c.stageParentAttachments(&record, &selection, groups)
			return attachments, err
		}
		return c.recoverParentRuntimeFromStore(ctx, sessionID, resume, executor, prep, recovery, parentRestartHandoff, "")
	}
	if _, mirror := source.(restoreSourceMirror); mirror {
		if _, _, err := c.mirrorRepairContents(&record, false, &selection); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	if record.NativeSessionID != nil && *record.NativeSessionID != archivedNativeSessionID {
		message := mismatchedCheckpointMessage(c, &record, &backend, archivedNativeSessionID)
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
		parent, hasParent := core.ProjectParentForSSH(backend.HostOS(), projectDirectory)
		if !hasParent {
			return core.MaterializedSession{}, errors.New("checkout has no parent")
		}
		workspace = parent
	}
	if prep.Request != nil {
		return core.MaterializedSession{}, prep.Request
	}
	if mirror, ok := source.(restoreSourceMirror); ok {
		transient, archive, err = c.openMirrorRepairArchive(&record, &mirror.value, false, &selection)
		if err != nil {
			return core.MaterializedSession{}, err
		}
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
	queuePolicy := checkpoint.QueueRestorePolicyRestore
	if resume.discardQueue {
		queuePolicy = checkpoint.QueueRestorePolicyDiscard
	}
	checkoutRoot := restoreTargetPath(&backend, checkout)
	spec := checkpoint.CheckpointRestoreSpec{
		WorkspaceRoot:         restoreTargetPath(&backend, workspace),
		ReportRoot:            nil,
		RelayRoot:             restoreTargetPath(&backend, root),
		HarnessHome:           restoreTargetPath(&backend, targets.TargetProfileHome(&backend, sessionID, &profile)),
		RestoreRepositories:   false,
		RestoreNative:         true,
		QueuePolicy:           queuePolicy,
		PrimaryRepositoryRoot: &checkoutRoot,
	}
	sourceID := resumeRestoreSourceId(source)
	if sourceID == nil {
		return core.MaterializedSession{}, errors.New("recovery source disappeared")
	}
	// The controller's durable queue/frontier may be newer than the copy.
	// Recover native files from the archive without replaying work already
	// completed since that archive was captured.
	// The conversation this recovery continues, if the copy holds one. A
	// restarted wake needs it, and the session loads it below.
	nativeSessionID, continues := archive.nativeSessionToLoad(true)
	restart := parentRestartUnavailable
	if continues {
		restart = parentRestartNative
	}
	canonical, lostWakes, err := currentParentProjection(sessionID, recovery, restart, spec.QueuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	seed, err := checkpoint.RelaySeedForRestore(&canonical, record.HarnessKind, true, spec.QueuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	history := archive.CanonicalSession
	if _, mirror := source.(restoreSourceMirror); mirror {
		history = &canonical
	}
	staged, err := prep.stage(ctx, c, sessionID, &backend, root, executor, workerstaging.WorkerFilePreparationInstall, workerstaging.LaunchHistoryRestored{Snapshot: history}, resume.directoryChange)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	spec.DestinationMemory, err = checkpoint.DestinationMemoryFromSettings(staged.Settings)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := restoreParentRelay(executor, &backend, sessionID, root, spec, &seed, archive.ArchivePath, sourceID); err != nil {
		return core.MaterializedSession{}, err
	}
	reportLostWakes(executor, sessionID, lostWakes)
	if c.State.Sessions.Index(sessionID).NativeSessionID == nil && continues {
		c.State.Sessions.GetMut(sessionID).NativeSessionID = &nativeSessionID
		if err := c.persistSessionState(sessionID); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	if err := executor.EndResumableWork("resume recovered parent"); err != nil {
		return core.MaterializedSession{}, err
	}
	return c.repairExistingEnvironment(ctx, sessionID, retainedWorkerInstalled{value: staged}, resume, executor, prep, nil)
}

const parentRecoverySpecName = "resume-parent-recovery.json"

// Native and relay-only repair publish the same retry input. Upload the
// spec last so the worker can never see a new request with a stale seed.
func restoreParentRelay(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID, root string, spec checkpoint.CheckpointRestoreSpec, seed *core.RestoredRelaySeed, archive string, sourceID restoreSourceId) error {
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged parent recovery files", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	upload := func(name string, value any, mode os.FileMode) error {
		body, err := core.SerdeJSON(value)
		if err != nil {
			return err
		}
		if name == parentRecoverySpecName && (spec.DirectoryHandoff != nil || spec.Previous != nil) {
			// Windows SSH already uploads through write-private-file.
			if windows, ok := targets.WindowsTargetOf(backend); !ok || windows.Local() {
				return uploadParentDirectoryReceipt(executor, backend, sessionID, root, name, body)
			}
		}
		local := filepath.Join(staging, name)
		if err := os.WriteFile(local, body, mode); err != nil {
			return err
		}
		return uploadCheckpointSpec(executor, backend, sessionID, local, root+"/"+name)
	}
	if sourceID != nil {
		if err := upload("resume-parent-recovery-source.json", restoreSourceIdReceiptKey(sourceID), 0o666); err != nil {
			return err
		}
	}
	remote := root + "/resume-parent-recovery.hel.zip"
	spec.ArchivePath = restoreTargetPath(backend, remote)
	if archive != "" {
		spec.RestoreAttachments = !spec.RestoreNative
		spec.ArchivePath = restoreArchivePath(backend, archive, spec.ArchivePath)
		if shouldUploadRestoreArchive(backend) {
			if err := uploadCheckpointSpec(executor, backend, sessionID, archive, remote); err != nil {
				return err
			}
		}
	}
	const seedName = "resume-parent-current-seed.json"
	if err := upload(seedName, seed, 0o666); err != nil {
		return err
	}
	if err := upload(parentRecoverySpecName, spec, 0o600); err != nil {
		return err
	}
	purpose := "rebuild missing parent relay from durable state"
	if spec.RestoreNative {
		purpose = "recover missing parent checkpoint state"
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, backend, sessionID, []string{
		root + "/hel", "worker", "restore-checkpoint", "--spec", root + "/" + parentRecoverySpecName, "--missing-parent", "--relay-seed", root + "/" + seedName,
	}, purpose)
	if err != nil {
		return err
	}
	restored, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return err
	}
	if spec.RestoreNative {
		var outcome checkpoint.ParentRecoveryOutcome
		if err := json.Unmarshal(restored.Stdout, &outcome); err != nil {
			return fmt.Errorf("read missing parent recovery result: %w", err)
		}
	}
	return nil
}

// A completed native repair owns its notice even after the copy is replaced.
// Before source receipts, only legacy archives could supply that history.
// An empty notice ID falls back to the restored relay seed.
func completedParentNotice(session *core.SessionRecord, backend *core.TargetsTargetLocator, root, prefix string, executor core.CommandExecutor) (createdAt, noticeID string, err error) {
	receipt, present, err := readWire[string](backend, session.ID, root, "resume-parent-recovery-source.json", executor)
	if err != nil {
		return "", "", err
	}
	if !present {
		if archive := session.Checkpoint; archive != nil {
			return archive.CreatedAt, prefix + "-" + archive.Sha256, nil
		}
		return "", "", nil
	}
	if rest, legacy := strings.CutPrefix(receipt, "legacy:"); legacy {
		if sha, createdAt, ok := strings.Cut(rest, ":"); ok && sha != "" && createdAt != "" {
			return createdAt, prefix + "-" + sha, nil
		}
		return "", recoveryNoticeIDForKey(prefix, receipt), nil
	}
	mirror, err := store.LoadPublishedGeneration(session.ID)
	if err != nil {
		return "", "", err
	}
	// The inventory can supply the date. A completed repair no longer needs
	// the payloads, and even a missing inventory must not block its notice.
	if mirror != nil {
		if _, digest, err := mirror.ReadManifest(); err == nil && restoreSourceIdReceiptKey(restoreSourceIdMirror{buildDir: mirror.BuildDir, manifestSHA256: digest}) == receipt {
			return mirror.PublishedAt, recoveryNoticeIDForKey(prefix, receipt), nil
		}
	}
	return "", recoveryNoticeIDForKey(prefix, receipt), nil
}

func (c *Controller) finishParentRecoveryNotice(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, root string, discardQueue bool, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession) (bool, error) {
	var connected *sessionruntime.StandaloneSession
	recorded := false
	defer func() {
		if connected != nil {
			connected.Close()
		}
	}()
	for {
		probe := workerstaging.WorkerRecoveryCommand(backend, root)
		output, err := executor.Execute(&probe)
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
			filename, prefix = parentRecoverySpecName, "resume-parent-recovery"
		case "checkout-partial":
			filename, prefix = "resume-checkout-recovery.json", "resume-checkout-recovery"
		default:
			return recorded, nil
		}
		session := c.State.Sessions.Index(sessionID)
		if relay == nil {
			plan, err := targets.ReconnectPlan(backend, sessionID)
			if err != nil {
				return false, err
			}
			if len(plan.Commands) == 0 {
				return false, errors.New("missing reconnect command")
			}
			connected, err = sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &plan.Commands[0], sessionID, executor, backend, root, workerRestartTimeout)
			if err != nil {
				return false, err
			}
			relay = connected
		}
		recordCheckpoint := session.Checkpoint
		var words l10n.Message
		var noticeID string
		if kind == "partial" {
			command, err := core.CommandOnLocator(core.SshTrafficClassControl, backend, sessionID, []string{"cat", root + "/" + filename}, "read completed parent recovery")
			if err != nil {
				return false, err
			}
			stored, err := targets.ExecuteChecked(executor, command)
			if err != nil {
				return false, err
			}
			var spec checkpoint.CheckpointRestoreSpec
			if err := json.Unmarshal(stored.Stdout, &spec); err != nil {
				return false, err
			}
			var handoff *core.ResumeDirectoryLaunch
			if session.ProjectDirectory != nil {
				handoff = spec.DirectoryHandoffFor(restoreTargetPath(backend, *session.ProjectDirectory))
			}
			if handoff != nil {
				words = l10n.Msg("The session resumed in a new directory with a summary of the conversation. No uncommitted edits were restored.")
				noticeID = "resume-directory-" + handoff.OperationID
			} else if !spec.RestoreNative {
				words = l10n.Msg("The missing parent runtime was rebuilt from durable state; native history, current files and live children were kept.")
			} else {
				var createdAt string
				createdAt, noticeID, err = completedParentNotice(session, backend, root, prefix, executor)
				if err != nil {
					return false, err
				}
				if createdAt != "" {
					words = l10n.Msg("Native history was restored from the recovery copy taken at %s where it was missing; files are current, existing native files and live children were kept.", createdAt)
				} else {
					words = l10n.Msg("Native history was restored from the recovery copy where it was missing; files are current, existing native files and live children were kept.")
				}
			}
		}
		var checkoutSelection *restoreSelection
		var checkoutSource restoreSource
		var recovery checkpoint.CheckoutRecoverySpec
		if kind == "checkout-partial" {
			if err := readCheckoutRecovery(sessionID, backend, root+"/"+filename, executor, &recovery); err != nil {
				return false, err
			}
			// The receipt owns publication. The original copy only supplies notice details.
			if selection, err := selectRestoreSource(session, &c.Config, restoreScopeGitOnly, nil); err == nil {
				if source, err := selection.intoSource(); err == nil && checkoutSourceMatches(&recovery, source, recordCheckpoint) {
					checkoutSource = source
					checkoutSelection = &selection
				}
			}
		}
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
			var seed core.RestoredRelaySeed
			if err := json.Unmarshal(stored.Stdout, &seed); err != nil {
				return false, err
			}
			if noticeID == "" {
				noticeID = "resume-parent-store-" + seed.EventFrontierDigest
			}
			if discardQueue {
				// A retry can clear the queue after the receipt was written.
				// The worker still retains the interrupted quota input.
				seed.QueuedPrompts = nil
			}
			groups, err := parentAttachments(&seed)
			if err != nil {
				return false, err
			}
			for _, group := range groups {
				if err := group.reportMissing(ctx, sessionID, executor, relay, seed.EventFrontierDigest); err != nil {
					return false, err
				}
			}
		} else if checkoutSource == nil {
			words = l10n.Msg("Checkout recovery completed; any current files and parent history were kept.")
		} else {
			var createdAt string
			switch source := checkoutSource.(type) {
			case restoreSourceLegacyArchive:
				createdAt = source.value.CreatedAt
			case restoreSourceMirror:
				createdAt = source.value.PublishedAt
			default:
				return false, errors.New("recovery copy disappeared")
			}
			if checkoutSelection != nil && len(checkoutSelection.MissingRepositories) != 0 {
				words = l10n.Msg("Checkout recovery completed using the recovery copy taken at %s; any current files and parent history were kept. The recovery copy did not restore these repositories: %s.",
					createdAt, strings.Join(checkoutSelection.MissingRepositories, ", "))
			} else {
				words = l10n.Msg("Checkout recovery completed using the recovery copy taken at %s; any current files and parent history were kept.", createdAt)
			}
		}
		if kind == "checkout-partial" {
			key := recovery.CheckpointSha256
			if _, legacy := checkoutSource.(restoreSourceLegacyArchive); legacy {
				key = restoreSourceIdReceiptKey(resumeRestoreSourceId(checkoutSource))
			}
			noticeID = recoveryNoticeIDForKey(prefix, key)
		}
		executor.NotifyNotice(words)
		if _, err := relay.Submit(ctx, noticeID, core.RecordNoticeOf(words)); err != nil {
			return false, err
		}
		if kind == "checkout-partial" {
			if err := c.removeCheckoutRecoveryStaging(sessionID, backend, &recovery, checkoutSource, recordCheckpoint, executor); err != nil {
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

type parentAttachmentGroup struct {
	promptID string // empty for retained quota input
	images   []core.AttachmentRef
	files    []core.FileAttachmentRef
}

// Archive selection and the recovery receipt must cover exactly the input
// the worker retains after queue selection. Quota input can span multiple
// turns, so check each reference without imposing a single message's limits.
func parentAttachments(seed *core.RestoredRelaySeed) ([]parentAttachmentGroup, error) {
	var groups []parentAttachmentGroup
	collect := func(id string, content []json.RawMessage) error {
		group := parentAttachmentGroup{promptID: id}
		for _, raw := range content {
			var block acp.ContentBlock
			if err := json.Unmarshal(raw, &block); err != nil {
				return err
			}
			switch {
			case block.Image != nil:
				ref, err := core.ImageReference(block.Image)
				if err != nil {
					return err
				}
				if ref != nil {
					group.images = append(group.images, *ref)
				}
			case block.ResourceLink != nil:
				ref, err := core.FileReference(block.ResourceLink)
				if err != nil {
					return err
				}
				if ref != nil {
					group.files = append(group.files, *ref)
				}
			}
		}
		if len(group.images)+len(group.files) != 0 {
			groups = append(groups, group)
		}
		return nil
	}
	for _, q := range seed.QueuedPrompts {
		if q.Kind.IsPrompt() {
			if err := collect(q.CommandID, q.Content); err != nil {
				return nil, err
			}
		}
	}
	if seed.Mailbox != nil {
		if err := collect("", seed.Mailbox.QuotaInput.Blocks()); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

func (r parentRecoveryCopy) attachmentArchive(seed *core.RestoredRelaySeed) (string, error) {
	if r.openArchive == nil {
		return "", nil
	}
	groups, err := parentAttachments(seed)
	if err != nil || len(groups) == 0 {
		return "", err
	}
	archive, err := r.openArchive(groups)
	return archive.ArchivePath, err
}

// Only the requested blobs may cross to the new target. The portable
// manifest path is the same in mirrors and checkpoints on every platform.
func (c *Controller) stageParentAttachments(record *core.SessionRecord, selection *restoreSelection, groups []parentAttachmentGroup) (*checkpoint.TransientArchive, verifiedResumeArchive, error) {
	const prefix = core.LiveSyncNativePrefix + core.ArchiveAttachmentDir + "/"
	wanted := make(map[string]bool)
	for _, group := range groups {
		for _, image := range group.images {
			wanted[prefix+image.Sha256] = true
		}
		for _, file := range group.files {
			wanted[prefix+file.Sha256] = true
		}
	}
	blobs := &checkpoint.VerifiedPublishedMirror{}
	if selection.Mirror != nil {
		blobs = selection.Mirror.Clone()
		blobs.RetainFiles(func(file *checkpoint.ManifestFile) bool {
			if !wanted[file.Path] {
				return false
			}
			delete(wanted, file.Path)
			return true
		})
	}
	var supplemental []core.NativeArtifact
	if len(wanted) != 0 {
		archive := selection.Archive
		if archive == nil {
			fallback := c.parentAttachmentCheckpoint(record)
			archive = &fallback
		}
		for i := range archive.Manifest.Payloads {
			payload := &archive.Manifest.Payloads[i]
			if payload.Role.Kind != core.PayloadRoleNativeArtifact || !wanted[payload.Path] {
				continue
			}
			data, err := checkpoint.ReadVerifiedCheckpointPayload(archive.ArchivePath, payload, core.MaxFileBytes)
			if err != nil {
				slog.Warn("could not read parent attachment from checkpoint", "session_id", record.ID, "error", err)
				continue
			}
			supplemental = append(supplemental, core.NativeArtifact{
				RelativePath: strings.TrimPrefix(payload.Path, core.LiveSyncNativePrefix),
				Data:         core.NativeArtifactDataBytes(data),
				Mode:         0600,
			})
		}
	}
	if len(blobs.Manifest().Files) == 0 && len(supplemental) == 0 {
		return nil, verifiedResumeArchive{}, nil
	}
	session := core.SessionManifest{ID: record.ID, HarnessKind: record.HarnessKind}
	target := core.TargetManifest{TemplateID: record.TargetTemplateID, TargetKind: "attachments", Details: map[string]string{}}
	bundle := core.BundleManifest{ID: record.BundleID}
	generated, err := checkpoint.SynthesizeVerifiedMirrorArchive(context.Background(), blobs, emptyRepairSnapshot(), session, target, bundle,
		nil, nil, core.CurrentDataLayout().MirrorArchiveTempDir(), supplemental...)
	if err != nil {
		return nil, verifiedResumeArchive{}, err
	}
	return verifyRepairArchive(record.ID, generated)
}

func (c *Controller) parentAttachmentCheckpoint(record *core.SessionRecord) verifiedResumeArchive {
	if record.Checkpoint == nil {
		slog.Warn("parent mirror lacks requested attachments and no checkpoint is available", "session_id", record.ID)
		return verifiedResumeArchive{}
	}
	var archive verifiedResumeArchive
	err := c.ensureRecoveryCopyOwned(restoreSourceLegacyArchive{value: *record.Checkpoint}, record.ID)
	if err == nil {
		archive, err = verifyResumeCheckpoint(record.ID, record.Checkpoint)
	}
	if err != nil {
		slog.Warn("could not verify parent attachment checkpoint", "session_id", record.ID, "error", err)
	}
	return archive
}

// Report missing images and files after trying the controller’s file store.
func (g parentAttachmentGroup) reportMissing(ctx context.Context, sessionID string, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession, frontier string) error {
	images, files := g.images, g.files
	imagePresence, _, err := relay.Client.AttachmentPresence(ctx, images, nil)
	if err != nil {
		return err
	}
	missing := slices.Contains(imagePresence, false)
	for i := range files {
		if err := relay.EnsureFileAttachment(ctx, &files[i]); err != nil {
			slog.Warn("could not recover file attachment",
				"session_id", sessionID, "attachment", files[i].Sha256, "error", err.Error())
			missing = true
		}
	}
	if !missing {
		return nil
	}
	var words l10n.Message
	var id string
	if g.promptID == "" {
		words = l10n.Msg("Some attachments from an interrupted turn could not be recovered. Please send them again.")
		id = "resume-missing-quota-" + frontier
	} else {
		attachmentKind := "image"
		if len(files) == 0 {
			words = l10n.Msg("Queued prompt %s could not recover its image attachments. Re-send this prompt with its images; its content and references remain in the transcript.", g.promptID)
		} else {
			attachmentKind = "attachment"
			words = l10n.Msg("Queued prompt %s could not recover all its attachments. Re-send this prompt with its attachments; its content and references remain in the transcript.", g.promptID)
		}
		digest := sha256.Sum256([]byte(g.promptID))
		id = fmt.Sprintf("resume-missing-%s-%s", attachmentKind, core.LowerHex(digest[:]))
	}
	executor.NotifyNotice(words)
	_, err = relay.Submit(ctx, id, core.RecordNoticeOf(words))
	return err
}

func readCheckoutRecovery(sessionID string, backend *core.TargetsTargetLocator, remoteSpec string, executor core.CommandExecutor, recovery *checkpoint.CheckoutRecoverySpec) error {
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		backend,
		sessionID,
		[]string{"cat", remoteSpec},
		"read checkout recovery receipt",
	)
	if err != nil {
		return err
	}
	stored, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return err
	}

	return json.Unmarshal(stored.Stdout, recovery)
}

func checkoutSourceMatches(recovery *checkpoint.CheckoutRecoverySpec, source restoreSource, recordCheckpoint *core.CheckpointMetadata) bool {
	id := resumeRestoreSourceId(source)
	_, legacy := source.(restoreSourceLegacyArchive)
	return id != nil && (recovery.CheckpointSha256 == restoreSourceIdReceiptKey(id) || (legacy && recordCheckpoint != nil && recovery.CheckpointSha256 == recordCheckpoint.Sha256))
}

// removeCheckoutRecoveryStaging checks that the staging a checkout recovery
// names is the one this session's recovery made, removes it, and prunes the
// worktree registration it left.
func (c *Controller) removeCheckoutRecoveryStaging(sessionID string, backend *core.TargetsTargetLocator, recovery *checkpoint.CheckoutRecoverySpec, checkoutSource restoreSource, recordCheckpoint *core.CheckpointMetadata, executor core.CommandExecutor) error {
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

	owned := recovery.Version == 1 && recovery.CheckpointSha256 != "" && (checkoutSource == nil || checkoutSourceMatches(recovery, checkoutSource, recordCheckpoint)) &&
		sameParent(stage, expectedRoot) &&
		!pathHasParentDir(stage)
	if owned {
		name, hasName := core.HostPathFileName(stage)
		owned = hasName && strings.HasPrefix(name, fmt.Sprintf(".mj-resume-%s-", sessionID))
	}

	removeStage := true
	if owned && checkoutSource == nil {
		removeStage, err = workerstaging.DirectoryAvailable(backend, stage, executor)
		if err != nil {
			return err
		}
		if removeStage {
			owned, err = checkoutMarkerMatches(sessionID, backend, recovery, executor)
			if err != nil {
				return fmt.Errorf("checkout recovery staging ownership changed; keeping it for inspection: %w", err)
			}
		}
	}
	if !owned {
		return errors.New("checkout recovery staging ownership changed; keeping it for inspection")
	}
	if removeStage {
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
	}
	// The effective checkout, which a borrowed one resolves to its owner's.
	effective, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	if managed, ok := effective.Effective().(core.CheckoutManagedWorktree); ok {
		worktree := managed.Worktree
		if worktree.Kind.Equal(core.ManagedCheckoutKindWorktree) && core.HostPathEqual(destination, worktree.WorktreeRoot) {
			// Only the staged worktree: the user's own missing worktrees can
			// be on a drive that is not mounted.
			name, ok := core.HostPathFileName(worktree.WorktreeRoot)
			if !ok {
				return errors.New("checkout has no name")
			}
			staged := *worktree
			staged.WorktreeRoot = core.Join(stage, name)
			if _, err := removeMissingLinkedWorktreeAdmin(executor, &staged, ""); err != nil {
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

// A missing attached directory can return even when no copy holds its files.
// Verification errors still take precedence over either refusal.
func (c *Controller) missingCheckoutRestoreError(sessionID string, selection *restoreSelection, missingDirectory string) error {
	if _, none := selection.Source.(restoreSourceNone); none {
		for _, failure := range selection.Failures {
			if !errors.Is(failure.err, errHistoryOnlyMirrorHasNoGit) {
				return selection.Failures.refusal()
			}
		}
	} else if missingDirectory == "" {
		return nil
	}
	if missingDirectory != "" {
		return missingResumeDirectoryRefusal(sessionID, missingDirectory, selection.Mirror)
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	if _, attached := checkout.(core.CheckoutAttached); attached {
		return core.RefusalPreconditionf("The attached directory is missing. Restore it at its original path")
	}
	return checkoutUnrestorableRefusal()
}

// lostCheckoutWithoutGitError is why a checkout lost with its host cannot be
// rebuilt when the mirror selected from session holds no Git and no
// history-only marker. A session has two recovery copies, its archive and its
// mirror, so with no archive recorded the mirror is the only one and the
// files are gone: a final refusal. An archive that failed to verify, or that
// the mirror outranked, might still restore the session, so the answer then
// stays plain.
func lostCheckoutWithoutGitError(session *core.SessionRecord) error {
	if session.Checkpoint != nil {
		return errors.New("The selected recovery copy contains no captured Git, and the original raw checkout was lost with its host; its checkout cannot be restored from this copy.")
	}
	return checkoutUnrestorableRefusal()
}

// checkoutUnrestorableRefusal: recorded data shows that no recovery copy
// holds the files of a checkout that is gone, whether it went missing from a
// kept environment or was lost with its host.
func checkoutUnrestorableRefusal() core.Refusal {
	return core.RefusalPreconditionf("This session's checkout is missing and no recovery copy holds its files, so Resume cannot restore it. Its conversation is still readable; start a new session to continue its work.").Final()
}

func checkoutMarkerMatches(sessionID string, backend *core.TargetsTargetLocator, recovery *checkpoint.CheckoutRecoverySpec, executor core.CommandExecutor) (bool, error) {
	// A failed file test alone cannot distinguish absence from a lookup error.
	const probe = `CDPATH= cd -P -- "$1" || exit 1
found=$(LC_ALL=C find . -mindepth 1 -maxdepth 1 -name "$2" -print) || exit 1
if [ -z "$found" ]; then printf absent
elif [ -L "$found" ]; then printf invalid
elif [ -f "$found" ]; then printf present; cat < "$found"
elif [ -e "$found" ]; then printf invalid
else exit 1; fi`
	cmd, err := core.CommandOnLocator(core.SshTrafficClassControl, backend, sessionID,
		[]string{"sh", "-c", probe, "sh", stripTildePrefix(recovery.StagingRoot), checkpoint.CheckoutRecoveryReadyMarker},
		"check staged checkout recovery identity")
	if err != nil {
		return false, err
	}
	output, err := targets.ExecuteChecked(executor, cmd)
	if err != nil {
		return false, err
	}
	switch string(output.Stdout) {
	case "absent":
		return false, nil
	case "present" + recovery.CheckpointSha256:
		return true, nil
	default:
		return false, errors.New("staged checkout recovery identity changed")
	}
}

type readyCheckout struct {
	backend          *core.TargetsTargetLocator
	root, remoteSpec string
}

func (c *Controller) readyCheckoutRecovery(ctx context.Context, sessionID string, executor core.CommandExecutor) (*readyCheckout, error) {
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	recovery, err := c.pendingCheckoutRecovery(sessionID, &backend, root, executor)
	if err != nil || recovery == nil {
		return nil, err
	}
	if exists, err := workerstaging.DirectoryAvailable(&backend, stripTildePrefix(recovery.StagingRoot), executor); err != nil || !exists {
		return nil, err
	}
	if ready, err := checkoutMarkerMatches(sessionID, &backend, recovery, executor); err != nil || !ready {
		return nil, err
	}
	return &readyCheckout{&backend, root, root + "/resume-checkout-recovery.json"}, nil
}

var errCheckoutIdentityChanged = errors.New("pending checkout recovery identity changed; all files were kept")

func (c *Controller) pendingCheckoutRecovery(sessionID string, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor) (*checkpoint.CheckoutRecoverySpec, error) {
	cmd := workerstaging.WorkerRecoveryCommand(backend, root)
	output, err := targets.ExecuteChecked(executor, cmd)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(output.Stdout)) != "checkout-partial" {
		return nil, nil
	}
	remoteSpec := root + "/resume-checkout-recovery.json"
	var recovery checkpoint.CheckoutRecoverySpec
	if err := readCheckoutRecovery(sessionID, backend, remoteSpec, executor, &recovery); err != nil {
		return nil, err
	}
	if stagesAtReadyMarker(&recovery) {
		return nil, nil
	}
	if err := c.checkCheckoutRecoveryStructure(sessionID, backend, &recovery); err != nil {
		return nil, err
	}
	return &recovery, nil
}

func checkoutStageParent(destination string, worktree *core.ManagedWorktree) (string, bool) {
	if worktree != nil {
		destination = worktree.WorktreeRoot
	}
	return core.HostPathParent(destination)
}

func (c *Controller) checkCheckoutRecoveryStructure(sessionID string, backend *core.TargetsTargetLocator, recovery *checkpoint.CheckoutRecoverySpec) error {
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	switch checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		if _, ok := checkout.ProjectDirectory(); !ok {
			return errors.New("managed project directory is missing")
		}
	case core.CheckoutManagedWorkspace:
	default:
		return errCheckoutIdentityChanged
	}
	destination, err := resumeCheckoutDirectory(c, sessionID, backend)
	if err != nil {
		return err
	}
	worktree := checkout.Effective().ManagedWorktree()
	targetPath := func(path string) string { return restoreTargetPath(backend, path) }
	allowedCheckouts, err := resumeCheckoutDirectories(c, sessionID, backend)
	if err != nil {
		return err
	}
	stageParent, ok := checkoutStageParent(destination, worktree)
	if !ok {
		return errors.New("checkout has no parent")
	}
	allowedDestination := core.HostPathEqual(recovery.DestinationCheckout, targetPath(destination))
	if !allowedDestination && worktree != nil {
		allowedDestination = core.HostPathEqual(recovery.DestinationCheckout, targetPath(worktree.WorktreeRoot))
	}
	for _, publication := range recovery.AdditionalCheckouts {
		known := slices.ContainsFunc(allowedCheckouts, func(path string) bool {
			return core.HostPathEqual(targetPath(path), publication.DestinationCheckout)
		})
		if !known ||
			!core.PathStartsWith(publication.StagedCheckout, recovery.StagingRoot) ||
			pathHasParentDir(publication.StagedCheckout) ||
			pathHasParentDir(publication.DestinationCheckout) {
			return errors.New("pending bundle recovery identity changed; all files were kept")
		}
	}
	stagingParent, stagingHasParent := core.HostPathParent(recovery.StagingRoot)
	stagingName, stagingHasName := core.HostPathFileName(recovery.StagingRoot)
	if recovery.Version != 1 ||
		recovery.CheckpointSha256 == "" ||
		!allowedDestination ||
		!stagingHasParent || !core.HostPathEqual(stagingParent, targetPath(stageParent)) ||
		!stagingHasName || !strings.HasPrefix(stagingName, fmt.Sprintf(".mj-resume-%s-", sessionID)) ||
		!core.PathStartsWith(recovery.StagedCheckout, recovery.StagingRoot) ||
		!core.PathStartsWith(recovery.Restore.WorkspaceRoot, recovery.StagingRoot) ||
		pathHasParentDir(recovery.StagingRoot) ||
		pathHasParentDir(recovery.StagedCheckout) ||
		pathHasParentDir(recovery.Restore.WorkspaceRoot) {
		return errCheckoutIdentityChanged
	}
	return nil
}

func (c *Controller) recoverMissingCheckout(ctx context.Context, sessionID string, resume resumeRepair, executor core.CommandExecutor, selection *restoreSelection, prep LifecycleWorker, holds AccountHolds) (core.MaterializedSession, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return core.MaterializedSession{}, fmt.Errorf("unknown session %s", sessionID)
	}
	record := *current
	source := selection.Source
	if err := c.missingCheckoutRestoreError(sessionID, selection, ""); err != nil {
		return core.MaterializedSession{}, err
	}
	// A container upgrade reaches here without Resume's check.
	if err := c.ensureRecoveryCopyOwned(source, sessionID); err != nil {
		return core.MaterializedSession{}, err
	}
	sourceID := restoreSourceIdReceiptKey(resumeRestoreSourceId(source))
	// The transient archive of a mirror source is removed when this returns,
	// after the staging directory below (Rust: the drop order of the locals).
	var transient *checkpoint.TransientArchive
	defer func() {
		if transient == nil {
			return
		}
		if err := transient.Close(); err != nil {
			slog.Warn("could not remove the transient recovery archive", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	// A mirror's archive can take long to build, so it waits until this pass
	// is the one that repairs.
	var archive verifiedResumeArchive
	plainDirectory := false
	switch source.(type) {
	case restoreSourceLegacyArchive:
		if selection.Archive == nil {
			return core.MaterializedSession{}, errors.New("selected archive was not verified")
		}
		archive = *selection.Archive
		for _, repository := range archive.Manifest.Repositories {
			plainDirectory = plainDirectory || repository.Metadata.PlainDirectory
		}
	case restoreSourceMirror:
		_, repositories, err := c.mirrorRepairContents(&record, true, selection)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		for _, repository := range repositories {
			plainDirectory = plainDirectory || repository.PlainDirectory
		}
	case restoreSourceNone:
		panic("missing recovery source already handled")
	}
	// Resume was accepted before this point, so the person reads these
	// answers only through the lifecycle failure. Restoring the directory
	// lets the next Resume succeed: a refusal, but not a final one, and its
	// sentence leaves the retry advice to the failure that words it.
	if plainDirectory {
		return core.MaterializedSession{}, core.RefusalPreconditionf("The attached directory is missing and the recovery copy did not capture it; the conversation and child sessions were kept. Restore the directory")
	}
	sourceToken := c.lazySessionGithubToken(ctx, sessionID)
	preflight, err := c.preflightRepositorySourcesWithSource(sessionID, record.TargetTemplateID, false, sourceToken, executor, selection)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, moved := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); moved {
		return core.MaterializedSession{}, errors.New("A repository source moved while Resume was starting. Everything was kept; retry Resume to confirm its replacement.")
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var destination string
	var worktree *core.ManagedWorktree
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		project, ok := checkout.ProjectDirectory()
		if !ok {
			return core.MaterializedSession{}, errors.New("managed project directory is missing")
		}
		rootPresent, err := workerstaging.DirectoryAvailable(&backend, effective.Worktree.WorktreeRoot, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if rootPresent {
			destination = project
		} else {
			destination = effective.Worktree.WorktreeRoot
		}
		copied := *effective.Worktree
		worktree = &copied
	case core.CheckoutManagedWorkspace:
		destination, err = resumeCheckoutDirectory(c, sessionID, &backend)
		if err != nil {
			return core.MaterializedSession{}, err
		}
	default:
		// Restoring the checkout lets the next Resume succeed, as above.
		return core.MaterializedSession{}, core.RefusalPreconditionf("The attached checkout is missing and cannot be rebuilt from the recovery copy; the conversation and child sessions were kept. Restore the checkout")
	}
	targetPath := func(path string) string { return restoreTargetPath(&backend, path) }
	livePath := func(path string) string {
		if rest, ok := core.PathStripPrefix(path, "~"); ok {
			return rest
		}
		return path
	}
	pendingCommand := workerstaging.WorkerRecoveryCommand(&backend, root)
	pending, err := executor.Execute(&pendingCommand)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if pending.Status != 0 {
		return core.MaterializedSession{}, errors.New("cannot inspect checkout recovery; everything was kept")
	}
	stageParent, ok := checkoutStageParent(destination, worktree)
	if !ok {
		return core.MaterializedSession{}, errors.New("checkout has no parent")
	}

	checkIdentity := func(recovery *checkpoint.CheckoutRecoverySpec) error {
		if !checkoutSourceMatches(recovery, source, record.Checkpoint) {
			return errCheckoutIdentityChanged
		}
		return c.checkCheckoutRecoveryStructure(sessionID, &backend, recovery)
	}
	remoteSpec := root + "/resume-checkout-recovery.json"
	var recovery checkpoint.CheckoutRecoverySpec
	// A saved recovery that cannot finish, whose staging is removed before its
	// replacement is saved.
	var abandoned *checkpoint.CheckoutRecoverySpec
	saved := strings.TrimSpace(core.LossyUTF8(pending.Stdout)) == "checkout-partial"
	if saved {
		if err := readCheckoutRecovery(sessionID, &backend, remoteSpec, executor, &recovery); err != nil {
			return core.MaterializedSession{}, err
		}
		if err := checkIdentity(&recovery); err != nil {
			return core.MaterializedSession{}, err
		}
		// A daemon from before #2795 staged checkouts at the top of the staging
		// root, so one could be staged at the worker's ready marker. The worker
		// then fails reading the marker, before it publishes anything, on every
		// retry. Nothing of that recovery is kept, so it starts again (#3108).
		if stagesAtReadyMarker(&recovery) {
			previous := recovery
			abandoned = &previous
			saved = false
		}
	}
	if !saved {
		permit, err := store.Require(ctx, sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		stage := core.Join(stageParent, fmt.Sprintf(".mj-resume-%s-%s", sessionID, permit.OperationID()))
		var stagedCheckout, workspace string
		if original := worktree; original != nil {
			name, ok := core.HostPathFileName(original.WorktreeRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("checkout has no name")
			}
			stagedRepository := core.Join(stage, name)
			project, ok := checkout.ProjectDirectory()
			if !ok {
				return core.MaterializedSession{}, errors.New("managed project directory is missing")
			}
			relative, ok := core.PathStripPrefix(project, original.WorktreeRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("prefix not found")
			}
			stagedProject := core.Join(stagedRepository, relative)
			workspace, ok = core.HostPathParent(stagedProject)
			if !ok {
				return core.MaterializedSession{}, errors.New("staged project has no parent")
			}
			if core.HostPathEqual(destination, original.WorktreeRoot) {
				stagedCheckout = stagedRepository
			} else {
				stagedCheckout = stagedProject
			}
		} else {
			var primary *core.ProjectRepository
			if bundle := record.ProjectBundle(&c.Config); bundle != nil {
				primary = bundle.Primary()
			}
			if primary == nil {
				return core.MaterializedSession{}, errors.New("current primary repository is missing")
			}
			// Checkouts are staged in a directory of their own, so no bundle
			// destination can reach the worker's own files at the top of the stage,
			// such as its ready marker (#2795).
			workspace = core.Join(stage, "workspace")
			stagedCheckout = core.Join(workspace, primary.Destination)
		}
		profile, err := c.Config.NamedProfile(record.LastProfile)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		additional := []checkpoint.CheckoutRecoveryPublication{}
		if worktree == nil {
			currentWorkspace := targets.WorkspaceRoot(&backend, record.ContainerWorkspace, record.ID)
			directories, err := resumeCheckoutDirectories(c, sessionID, &backend)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			for _, path := range directories {
				if core.HostPathEqual(path, destination) {
					continue
				}
				relative, ok := core.PathStripPrefix(path, currentWorkspace)
				if !ok {
					return core.MaterializedSession{}, errors.New("prefix not found")
				}
				additional = append(additional, checkpoint.CheckoutRecoveryPublication{
					StagedCheckout:      targetPath(core.Join(workspace, relative)),
					DestinationCheckout: targetPath(path),
				})
			}
		}
		recovery = checkpoint.CheckoutRecoverySpec{
			Version:             1,
			CheckpointSha256:    sourceID,
			StagingRoot:         targetPath(stage),
			StagedCheckout:      targetPath(stagedCheckout),
			DestinationCheckout: targetPath(destination),
			AdditionalCheckouts: additional,
			Restore: checkpoint.CheckpointRestoreSpec{
				ArchivePath: restoreArchivePath(
					&backend,
					archive.ArchivePath,
					targetPath(root+"/resume-checkout-recovery.hel.zip"),
				),
				WorkspaceRoot:         targetPath(workspace),
				ReportRoot:            nil,
				RelayRoot:             targetPath(root),
				HarnessHome:           targetPath(targets.TargetProfileHome(&backend, sessionID, &profile)),
				RestoreRepositories:   true,
				RestoreNative:         false,
				QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
				PrimaryRepositoryRoot: nil,
			},
		}
		if err := checkIdentity(&recovery); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	destination = livePath(recovery.DestinationCheckout)
	if prep.Request != nil {
		return core.MaterializedSession{}, prep.Request
	}
	if mirror, ok := source.(restoreSourceMirror); ok {
		transient, archive, err = c.openMirrorRepairArchive(&record, &mirror.value, true, selection)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		// A prior attempt's transient archive is gone. The source ID
		// above binds this retry; pass this attempt's fresh archive path.
		recovery.Restore.ArchivePath = restoreArchivePath(
			&backend,
			archive.ArchivePath,
			targetPath(root+"/resume-checkout-recovery.hel.zip"),
		)
	}
	mkdir, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&backend,
		sessionID,
		[]string{"mkdir", "-p", root},
		"create parent root for checkout recovery",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, mkdir); err != nil {
		return core.MaterializedSession{}, err
	}
	// Before the replacement is saved, so an interruption leaves the abandoned
	// specification to be found and removed again.
	if abandoned != nil {
		if err := c.removeCheckoutRecoveryStaging(sessionID, &backend, abandoned, source, record.Checkpoint, executor); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return core.MaterializedSession{}, err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged checkout recovery specification", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	localSpec := filepath.Join(staging, "checkout-spec.json")
	body, err := core.SerdeJSON(recovery)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSpec, body, 0o600); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSpec, remoteSpec); err != nil {
		return core.MaterializedSession{}, err
	}
	available, err := workerstaging.DirectoryAvailable(&backend, destination, executor)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	missing := !available
	for _, publication := range recovery.AdditionalCheckouts {
		available, err := workerstaging.DirectoryAvailable(&backend, livePath(publication.DestinationCheckout), executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		missing = missing || !available
	}
	if missing {
		if staged := worktree; staged != nil {
			original := *staged
			name, ok := core.HostPathFileName(original.WorktreeRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("checkout has no name")
			}
			staged.WorktreeRoot = core.Join(livePath(recovery.StagingRoot), name)
			if !core.HostPathEqual(destination, original.WorktreeRoot) {
				staged.Kind = core.ManagedCheckoutKindClone
			}
			if staged.Kind.Equal(core.ManagedCheckoutKindWorktree) {
				recoveryRef, err := preserveRetainedManagedWorktreeBranch(executor, staged)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				executor.NotifyNotice(l10n.Msg("The retained branch tip is kept at %s while the missing checkout is recovered.", recoveryRef))
				if err := unregisterMissingWorktree(executor, sessionID, &original); err != nil {
					return core.MaterializedSession{}, err
				}
			}
			if _, err := restoreManagedWorktreeAt(executor, sessionID, staged, ManagedCheckoutGithubToken(c.Config.Github, sourceToken), record.Checkout); err != nil {
				return core.MaterializedSession{}, err
			}
		} else {
			bundle, err := backendSessionBundle(&record, &c.Config, executor)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			var needsToken bool
			existingRepositories := map[string]struct{}{}
			for _, repository := range bundle.Repositories {
				dotGit := core.Join(core.Join(livePath(recovery.Restore.WorkspaceRoot), repository.Destination), ".git")
				present, err := workerstaging.DirectoryAvailable(&backend, dotGit, executor)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if present {
					existingRepositories[repository.Destination] = struct{}{}
				} else if repository.URL != nil && core.IsGithubHTTPSURL(*repository.URL) {
					needsToken = true
				}
			}
			var githubToken *string
			if needsToken {
				githubToken, err = sourceToken()
				if err != nil {
					return core.MaterializedSession{}, err
				}
			}
			plan, err := targets.RecoverCheckoutPlan(
				&backend,
				sessionID,
				&bundle,
				livePath(recovery.Restore.WorkspaceRoot),
				core.FixedGithubToken(githubToken),
				existingRepositories,
			)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if err := executeSetupPlan(sessionID, &plan, executor); err != nil {
				return core.MaterializedSession{}, err
			}
		}
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	if shouldUploadRestoreArchive(&backend) {
		if err := uploadCheckpointSpec(executor, &backend, sessionID, archive.ArchivePath, root+"/resume-checkout-recovery.hel.zip"); err != nil {
			return core.MaterializedSession{}, err
		}
	}

	return c.runCheckoutPublication(ctx, sessionID, resume, readyCheckout{&backend, root, remoteSpec}, prep, executor, holds)
}

func (c *Controller) completeReadyCheckoutRecovery(ctx context.Context, sessionID string, resume resumeRepair, ready readyCheckout, prep LifecycleWorker, executor core.CommandExecutor, holds AccountHolds) (core.MaterializedSession, error) {
	if prep.Request != nil {
		return core.MaterializedSession{}, prep.Request
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := c.prepareSubagentReportDir(sessionID, ready.backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	return c.runCheckoutPublication(ctx, sessionID, resume, ready, prep, executor, holds)
}

func (c *Controller) runCheckoutPublication(ctx context.Context, sessionID string, resume resumeRepair, ready readyCheckout, prep LifecycleWorker, executor core.CommandExecutor, holds AccountHolds) (core.MaterializedSession, error) {
	backend, root, remoteSpec := ready.backend, ready.root, ready.remoteSpec
	// Restore only the checkout. The live parent still owns hel, its profile,
	// and the cache launchers until it accepts the replacement.
	executable := root + "/hel"
	if p := prep.Prepared; p != nil && (p.Launch != nil || p.Err != nil) {
		if err := c.validateLiveCheckoutPrepared(ctx, sessionID, backend, prep); err != nil {
			return core.MaterializedSession{}, err
		}
		var err error
		executable, err = p.Candidate.Executable()
		if err != nil {
			return core.MaterializedSession{}, err
		}
	} else {
		// A dead parent still needs its profile installed for recovery.
		if _, err := prep.stage(ctx, c, sessionID, backend, root, executor, workerstaging.WorkerFilePreparationInstall, workerstaging.LaunchHistoryStored{}, resume.directoryChange); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	restore, err := core.CommandOnLocator(
		core.SshTrafficClassBulk,
		backend,
		sessionID,
		core.InEnglishAt(backend, []string{
			executable,
			"worker",
			"restore-checkpoint",
			"--spec",
			remoteSpec,
			"--missing-checkout",
		}),
		"publish recovered checkout without replacement",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, restore); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.EndResumableWork("resume recovered checkout"); err != nil {
		return core.MaterializedSession{}, err
	}

	return c.publishAndContinueCheckoutRecovery(ctx, sessionID, resume, backend, root, prep, executor, holds)
}

func (c *Controller) publishAndContinueCheckoutRecovery(ctx context.Context, sessionID string, resume resumeRepair, backend *core.TargetsTargetLocator, root string, prep LifecycleWorker, executor core.CommandExecutor, holds AccountHolds) (core.MaterializedSession, error) {
	// No replacement can launch during repairing. Any live boot still predates publication.
	boot, err := liveParentBoot(executor, backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, c.settleRepairFailure(sessionID, executor, err)
	}
	var before *string
	if boot != "" {
		before = &boot
	}
	if d := resume.durable; d != nil {
		if err := store.PublishSessionResumeCheckout(sessionID, d.intent.OperationID, before); err != nil {
			return core.MaterializedSession{}, c.settleRepairFailure(sessionID, executor, d.refusal(err))
		}
	}
	return c.continueCheckoutRepair(ctx, sessionID, resume, before, prep, executor, holds)
}

// stagesAtReadyMarker reports whether a checkout recovery stages a checkout at
// the worker's ready marker or under it.
func stagesAtReadyMarker(recovery *checkpoint.CheckoutRecoverySpec) bool {
	marker := core.Join(recovery.StagingRoot, checkpoint.CheckoutRecoveryReadyMarker)
	return core.PathStartsWith(recovery.StagedCheckout, marker) ||
		slices.ContainsFunc(recovery.AdditionalCheckouts, func(publication checkpoint.CheckoutRecoveryPublication) bool {
			return core.PathStartsWith(publication.StagedCheckout, marker)
		})
}

// parentRecoveryCopy is what a verified recovery copy gives a parent whose
// worker is gone: a legacy archive's canonical session, or a mirror's worker
// fields. The zero value is no copy.
type parentRecoveryCopy struct {
	archived    *core.CanonicalSessionSnapshot
	fields      *core.SyncWorkerFields
	openArchive func([]parentAttachmentGroup) (verifiedResumeArchive, error)
}

// The worker renders restarts as a note. A native restore needs evidence
// that the conversation already saw the wake. A fresh relay instead hands
// the saved task to the new conversation under that restart's command ID.
type parentRestartContext int

const (
	parentRestartUnavailable parentRestartContext = iota
	parentRestartNative
	parentRestartHandoff
)

// Older copies can replay consumed input or revive cancelled schedules.
// Mirrors record only the event ordinal.
func (r parentRecoveryCopy) exactMailbox(canonical *core.CanonicalSessionSnapshot) *core.CanonicalMailbox {
	if r.archived != nil {
		if r.archived.EventFrontier != canonical.EventFrontier || r.archived.EventFrontierDigest != canonical.EventFrontierDigest {
			return nil
		}
		return r.archived.Mailbox
	}
	if r.fields != nil && r.fields.Ordinal == canonical.EventFrontier {
		return &r.fields.Mailbox.Mailbox
	}
	return nil
}

func (r parentRecoveryCopy) restoreProjectedMailbox(canonical *core.CanonicalSessionSnapshot, restart parentRestartContext) {
	if canonical.Mailbox != nil {
		return // The archive itself supplied the canonical session.
	}
	saved := r.exactMailbox(canonical)
	if saved == nil {
		return
	}
	mailbox := core.CanonicalMailbox{ScheduledWakes: core.DeepClone(saved.ScheduledWakes)}
	if restart == parentRestartHandoff && !saved.QuotaInput.IsEmpty() {
		mailbox.QuotaInput = core.DeepClone(saved.QuotaInput)
		// Only exact queued IDs own claims. No active turn is being settled.
		reconcileMirrorMailbox(&mailbox, &canonical.PendingPromptContext, canonical.QueuedPrompts, "")
	}
	if !mailbox.IsEmpty() {
		canonical.Mailbox = &mailbox
	}
}

// Another interruption may have advanced the queued ID since capture.
// Prefer an exact match, and only borrow the payload from a prior generation.
func capturedParentPrompt(prompts []core.CanonicalQueuedPrompt, queuedID string, matches func(*core.CanonicalQueuedPrompt) bool) *core.CanonicalQueuedPrompt {
	var prior *core.CanonicalQueuedPrompt
	for i := range prompts {
		q := &prompts[i]
		if len(q.Content) == 0 || !matches(q) {
			continue
		}
		if q.CommandID == queuedID {
			return q
		}
		if prior == nil {
			prior = q
		}
	}
	return prior
}

// A capture can supply prepared input, but only the projection decides
// which commands remain queued and in what order.
func (r parentRecoveryCopy) restorePreparedRestart(q *core.CanonicalQueuedPrompt) error {
	if !q.Kind.IsPrompt() || !core.IsRestartContinuation(q.CommandID) {
		return nil
	}
	command, err := q.RelayCommand()
	if err != nil || !core.RelayCommandAcceptsPromptContext(command) {
		return err
	}
	blocks, _ := core.RelayCommandPromptBlocks(command)
	if _, ok := preparedRestartTask(blocks); ok {
		q.PreparedRestart = true
		return nil
	}
	var saved []core.CanonicalQueuedPrompt
	if r.archived != nil {
		saved = r.archived.QueuedPrompts
	} else if r.fields != nil && r.fields.QueuedPrompts != nil {
		saved = *r.fields.QueuedPrompts
	}
	prepared := capturedParentPrompt(saved, q.CommandID, func(candidate *core.CanonicalQueuedPrompt) bool {
		return candidate.Kind.IsPrompt() && candidate.PreparedRestart && isMirrorReplayAlias(candidate.CommandID, q.CommandID)
	})
	if prepared != nil {
		q.Content = slices.Clone(prepared.Content)
		q.PreparedRestart = true
	}
	return nil
}

func (r parentRecoveryCopy) wakePrompt(queuedID string, restart parentRestartContext) ([]json.RawMessage, bool) {
	matches := func(savedID string) bool {
		if core.CarriedCommand(savedID) != core.CarriedCommand(queuedID) {
			return false
		}
		return !core.IsRestartContinuation(queuedID) || restart == parentRestartHandoff ||
			(restart == parentRestartNative && core.IsRestartContinuation(savedID))
	}
	if r.archived != nil {
		saved := capturedParentPrompt(r.archived.QueuedPrompts, queuedID, func(candidate *core.CanonicalQueuedPrompt) bool {
			return matches(candidate.CommandID)
		})
		if saved != nil {
			return slices.Clone(saved.Content), saved.PreparedRestart && core.IsRestartContinuation(queuedID)
		}
	}
	if r.fields != nil {
		prompts := r.fields.Mailbox.WakePrompts
		if len(prompts[queuedID]) != 0 && matches(queuedID) {
			return slices.Clone(prompts[queuedID]), false
		}
		for _, id := range slices.Sorted(maps.Keys(prompts)) {
			if len(prompts[id]) != 0 && matches(id) {
				return slices.Clone(prompts[id]), false
			}
		}
	}
	return nil, false
}

// The parent's queue and frontier, from the daemon's projection when it has
// one, with the queued mailbox wakes it could not restore. The projection
// keeps no payload for a queued wake, and the worker that held it is gone:
// take it from the recovery copy when that holds it, and otherwise leave the
// wake out. The caller reports those once its restore has succeeded.
func currentParentProjection(sessionID string, recovery parentRecoveryCopy, restart parentRestartContext, queuePolicy checkpoint.QueueRestorePolicy) (core.CanonicalSessionSnapshot, []string, error) {
	archived := recovery.archived
	materialized, err := store.LoadMaterializedSession(sessionID)
	if err != nil {
		return core.CanonicalSessionSnapshot{}, nil, err
	}
	if materialized == nil {
		if archived == nil {
			return core.CanonicalSessionSnapshot{}, nil, errors.New("No durable parent relay state or recovery copy is available; files and children were kept. Supply a recovery copy and retry Resume.")
		}
		return core.DeepClone(*archived), nil, nil
	}
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
	if err != nil {
		return core.CanonicalSessionSnapshot{}, nil, err
	}
	var lost []string
	if queuePolicy.KeepsQueue() {
		lost, err = recovery.restoreParentQueue(sessionID, &canonical, restart)
		if err != nil {
			return core.CanonicalSessionSnapshot{}, nil, err
		}
	}
	recovery.restoreProjectedMailbox(&canonical, restart)
	return canonical, lost, nil
}

func (recovery parentRecoveryCopy) restoreParentQueue(sessionID string, canonical *core.CanonicalSessionSnapshot, restart parentRestartContext) ([]string, error) {
	var lost []string
	kept := canonical.QueuedPrompts[:0]
	for _, queued := range canonical.QueuedPrompts {
		if len(queued.Content) == 0 && core.CarriesMailboxWake(queued.CommandID) {
			if restart == parentRestartUnavailable && core.IsRestartContinuation(queued.CommandID) {
				lost = append(lost, queued.CommandID)
				continue
			}
			queued.Content, queued.PreparedRestart = recovery.wakePrompt(queued.CommandID, restart)
		}
		if !queued.PreparedRestart {
			if err := recovery.restorePreparedRestart(&queued); err != nil {
				return nil, err
			}
		}
		if len(queued.Content) == 0 && core.CarriesMailboxWake(queued.CommandID) {
			lost = append(lost, queued.CommandID)
			continue
		}
		kept = append(kept, queued)
	}
	canonical.QueuedPrompts = kept
	if err := restoreSteeringHold(sessionID, canonical, canonical.EventFrontier, recovery.archived, nil); err != nil {
		return nil, err
	}
	return lost, nil
}

// restoreSteeringHold uses the exact settled frontier, falling back to an
// archive only if the projection does not cover it. A mirror rolls native
// state back to the capture, so a later steer cannot have reached it.
func restoreSteeringHold(sessionID string, canonical *core.CanonicalSessionSnapshot, capture uint64, archived *core.CanonicalSessionSnapshot, renames map[string]string) error {
	projected, err := store.LoadSessionSteering(sessionID)
	if err != nil {
		return err
	}
	var hold *core.CanonicalUncertainSteering
	if projected != nil && projected.ThroughOrdinal == canonical.EventFrontier && projected.ThroughDigest == canonical.EventFrontierDigest {
		if steering := projected.Steering; steering != nil && steering.HoldsQueue() && projected.AcceptedOrdinal <= capture {
			held := core.CanonicalUncertainSteeringFrom(steering)
			hold = &held
		}
	} else if archived != nil {
		hold = archived.UncertainSteering
	}
	attachSteeringHold(canonical, hold, renames)
	return nil
}

// A hold follows the replay ID of its prompt only if that prompt survived
// queue selection. Never rename the copy a later retry starts from.
func attachSteeringHold(canonical *core.CanonicalSessionSnapshot, hold *core.CanonicalUncertainSteering, renames map[string]string) {
	if hold == nil {
		return
	}
	held := core.DeepClone(*hold)
	if replay, ok := renames[held.QueuedPromptID]; ok {
		held.QueuedPromptID = replay
	}
	if slices.ContainsFunc(canonical.QueuedPrompts, func(queued core.CanonicalQueuedPrompt) bool {
		return queued.Kind.IsPrompt() && queued.CommandID == held.QueuedPromptID
	}) {
		canonical.UncertainSteering = &held
	}
}

// Tell the person which queued mailbox wakes a recovered parent left out.
func reportLostWakes(executor core.CommandExecutor, sessionID string, lost []string) {
	if len(lost) == 0 {
		return
	}
	debug := make([]string, len(lost))
	for i, id := range lost {
		debug[i] = core.RustDebugString(id)
	}
	slog.Warn("queued mailbox wakes left with their worker; they are not in the recovered queue",
		"session_id", sessionID, "lost", "["+strings.Join(debug, ", ")+"]")
	executor.NotifyNotice(lostWakesNotice(len(lost)))
}

// Repeated interruptions can leave only the recovery note in the queue.
// Recover the original input from this context, never from before /clear.
func interruptedInput(canonical *core.CanonicalSessionSnapshot, id string) []json.RawMessage {
	start := canonical.CurrentContextStart()
	for i := len(canonical.Transcript) - 1; i >= 0; i-- {
		item := &canonical.Transcript[i]
		command, ok := strings.CutPrefix(item.StableID, "user:")
		if !ok || (start != 0 && item.Position <= start) || core.IsRestartContinuation(command) || core.CarriedCommand(command) != core.CarriedCommand(id) {
			continue
		}
		if user, ok := item.Body.(core.CanonicalTranscriptBodyUser); ok {
			return user.Content
		}
	}
	return nil
}

// Only the exact envelope produced below survives an untyped round trip.
func preparedRestartTask(blocks []acpschema.ContentBlock) (string, bool) {
	if len(blocks) < 2 || blocks[0].Resource == nil {
		return "", false
	}
	history := blocks[0].Resource.Resource.TextResourceContents
	note := blocks[len(blocks)-1].Text
	if history == nil || history.URI != core.HiddenPromptContextURI || note == nil || note.Text != core.RestartRecoveryNote {
		return "", false
	}
	for _, block := range blocks[1 : len(blocks)-1] {
		if block.Text != nil {
			return "", false
		}
	}
	return history.Text, true
}

// A queued slash command keeps its routing. Text recovered from history,
// even a slash command, is only context for the agent handling the note.
func prepareParentRestart(q *core.CanonicalQueuedPrompt, canonical *core.CanonicalSessionSnapshot) (taskBytes int, missing bool, err error) {
	command, err := q.RelayCommand()
	if err != nil || !core.RelayCommandAcceptsPromptContext(command) {
		return 0, false, err
	}
	blocks, _ := core.RelayCommandPromptBlocks(command)
	content := q.Content
	endsWithNote := len(blocks) != 0 && blocks[len(blocks)-1].Text != nil && blocks[len(blocks)-1].Text.Text == core.RestartRecoveryNote
	if task, ok := preparedRestartTask(blocks); ok {
		q.PreparedRestart = true
		return len(task), false, nil
	}
	// A typed capture is authoritative even if it used a different envelope.
	if q.PreparedRestart {
		return 0, false, nil
	}
	if !core.CarriesMailboxWake(q.CommandID) && (len(blocks) == 0 || (len(blocks) == 1 && endsWithNote)) {
		original := *q
		original.Content = interruptedInput(canonical, q.CommandID)
		command, err = original.RelayCommand()
		if err != nil {
			return 0, false, err
		}
		blocks, _ = core.RelayCommandPromptBlocks(command)
		content = original.Content
	}
	// Keep the untrusted-event wrapper on wakes and the original ACP
	// encoding of non-text blocks for worker-side attachment resolution.
	var parts []string
	var media []json.RawMessage
	for j, block := range blocks {
		if block.Text == nil {
			media = append(media, content[j])
		} else if block.Text.Text != core.RestartRecoveryNote {
			parts = append(parts, block.Text.Text)
		}
	}
	task := strings.Join(parts, "\n")
	switch {
	case strings.TrimSpace(task) != "":
		task = "Original input to the interrupted turn (later instructions take precedence):\n" + task
	case len(media) != 0:
		task = "The interrupted turn received the accompanying attachments. Later instructions take precedence."
	default:
		missing = true
		task = "The interrupted task is unavailable. Ask the user for it before continuing."
	}
	history, err := json.Marshal(core.HiddenPromptContextBlock(task))
	if err != nil {
		return 0, false, err
	}
	note, err := restartNoteBlock()
	if err != nil {
		return 0, false, err
	}
	q.Content = slices.Concat([]json.RawMessage{history}, media, []json.RawMessage{note})
	q.PreparedRestart = true
	return len(task), missing, nil
}

// Only recent history is shared. Keep the task and its attachments on
// the restart itself so removing it cannot pass them to another prompt.
func seedParentRestarts(seed *core.RestoredRelaySeed, canonical *core.CanonicalSessionSnapshot, budget int, handoff *core.ResumeDirectoryLaunch) ([]string, error) {
	var missing []string
	var longest int
	for i := range seed.QueuedPrompts {
		q := &seed.QueuedPrompts[i]
		if !q.Kind.IsPrompt() || !core.IsRestartContinuation(q.CommandID) {
			continue
		}
		// A projection may retain the task without the shared handoff.
		if q.PreparedRestart && seed.PendingPromptContext != nil {
			continue
		}
		size, unavailable, err := prepareParentRestart(q, canonical)
		if err != nil {
			return nil, err
		}
		if unavailable {
			missing = append(missing, q.CommandID)
		}
		longest = max(longest, size)
	}
	if seed.PendingPromptContext != nil {
		budget -= len(*seed.PendingPromptContext)
	}
	if (longest > 0 || handoff != nil) && len(canonical.Transcript) > 0 && budget > longest {
		// A queued task may also have a user row. Sharing it here would
		// undo cancellation even when the worker drops the whole command.
		tasks := make(map[string]bool)
		for _, q := range seed.QueuedPrompts {
			if q.PreparedRestart {
				tasks[core.CarriedCommand(q.CommandID)] = true
			}
		}
		shared := *canonical
		shared.Transcript = slices.DeleteFunc(slices.Clone(canonical.Transcript), func(item core.CanonicalTranscriptItem) bool {
			id, user := strings.CutPrefix(item.StableID, "user:")
			return user && tasks[core.CarriedCommand(id)]
		})
		if recent := mjimport.RenderRecentSnapshot(&shared, budget-longest); recent != "" {
			// A retained journal takes precedence over the seed. The launch
			// prefix reaches both and applies exactly once before promotion.
			if handoff != nil {
				note := &handoff.PromptContext
				prependRestoreContext(&note, recent)
				handoff.PromptContext = *note
			} else {
				prependRestoreContext(&seed.PendingPromptContext, recent)
			}
		}
	}
	return missing, nil
}

// An interrupted repair can leave just a marker, or a receipt staged for
// a directory that was never published. Only the current binding owns it.
func parentDirectoryHandoff(session *core.SessionRecord, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor) (*core.ResumeDirectoryLaunch, error) {
	if session.ProjectDirectory == nil {
		return nil, nil
	}
	// Unlike a worker restore request, a marker need not contain a full spec.
	type parentReceipt checkpoint.CheckpointRestoreSpec
	receipt, present, err := readWire[parentReceipt](backend, session.ID, root, parentRecoverySpecName, executor)
	if err != nil || !present {
		return nil, err
	}
	return (*checkpoint.CheckpointRestoreSpec)(&receipt).DirectoryHandoffFor(restoreTargetPath(backend, *session.ProjectDirectory)), nil
}

func (c *Controller) recoverParentRuntimeFromStore(ctx context.Context, sessionID string, resume resumeRepair, executor core.CommandExecutor, prep LifecycleWorker, recovery parentRecoveryCopy, restart parentRestartContext, unverified string) (core.MaterializedSession, error) {
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	dead, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if !workerLivenessIsDead(dead) {
		return core.MaterializedSession{}, errors.New("Parent runtime cannot be reconstructed while its worker may be live; everything was kept. Retry Resume.")
	}
	queuePolicy := checkpoint.QueueRestorePolicyRestore
	if resume.discardQueue {
		queuePolicy = checkpoint.QueueRestorePolicyDiscard
	}
	canonical, lostWakes, err := currentParentProjection(sessionID, recovery, restart, queuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.MaterializedSession{}, fmt.Errorf("unknown session %s", sessionID)
	}
	seed, err := checkpoint.RelaySeedForRestore(&canonical, session.HarnessKind, restart == parentRestartNative, queuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	if prep.Request != nil {
		return core.MaterializedSession{}, prep.Request
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	// Never expose prospective settings to a lifecycle save. In particular
	// a failed stage or a cancelled preparation must leave the old binding.
	staging := *c
	var previous *checkpoint.ParentDirectoryReceipt
	if resume.replacement != nil {
		// The store still names the committed workspace until publication.
		// Retain its exact handoff across any number of failed candidates.
		handoff, err := parentDirectoryHandoff(session, &backend, root, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if handoff != nil {
			previous = &checkpoint.ParentDirectoryReceipt{
				WorkspaceRoot:    restoreTargetPath(&backend, *session.ProjectDirectory),
				DirectoryHandoff: handoff,
			}
		}
		// The journal may have changed native conversations while detached.
		// Only the worker knows which identity precedes this handoff.
		resume.directoryChange.DiscardNative = true
		next := staging.State.Sessions.GetMut(sessionID)
		applyResumeDirectory(next, resume.replacement)
		next.NativeSessionID = nil
	}
	workspace, err := resumeCheckoutDirectory(&staging, sessionID, &backend)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	profile, err := c.Config.NamedProfile(session.LastProfile)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var missing []string
	if restart == parentRestartHandoff {
		budget := mjimport.ProfileHandoffBytes(&profile)
		if resume.directoryChange != nil && resume.replacement == nil {
			// Replay the receipt verbatim without summarizing it again.
			budget = 0
		}
		missing, err = seedParentRestarts(&seed, &canonical, budget, resume.directoryChange)
		if err != nil {
			return core.MaterializedSession{}, err
		}
	}
	staged, err := prep.stage(ctx, &staging, sessionID, &backend, root, executor, workerstaging.WorkerFilePreparationInstall, workerstaging.LaunchHistoryStored{}, resume.directoryChange)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	spec := checkpoint.CheckpointRestoreSpec{
		DirectoryHandoff: resume.directoryChange,
		Previous:         previous,
		WorkspaceRoot:    restoreTargetPath(&backend, workspace),
		RelayRoot:        restoreTargetPath(&backend, root),
		HarnessHome:      restoreTargetPath(&backend, targets.TargetProfileHome(&backend, sessionID, &profile)),
		QueuePolicy:      queuePolicy,
	}
	archivePath, err := recovery.attachmentArchive(&seed)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := restoreParentRelay(executor, &backend, sessionID, root, spec, &seed, archivePath, nil); err != nil {
		return core.MaterializedSession{}, err
	}
	reportLostWakes(executor, sessionID, lostWakes)
	for _, id := range missing {
		executor.NotifyNotice(l10n.Msg("Queued prompt %s is missing its interrupted task. Please send the task again.", id))
	}
	if unverified != "" {
		slog.Warn("no recovery copy verifies; rebuilt a parent that names no native conversation without one",
			"session_id", sessionID, "error", unverified)
		executor.NotifyNotice(l10n.Msg("No recovery copy verified, so recovery continues without one: this session has no native conversation for a copy to restore. The daemon log records why each copy failed."))
	}
	if err := executor.EndResumableWork("start reconstructed parent runtime"); err != nil {
		return core.MaterializedSession{}, err
	}
	if resume.replacement != nil {
		// The old boot is dead and the receipt is durable. A fresh Resume
		// after a failed start now finds a partial parent recovery in B.
		rebound := staging.State.Sessions.Index(sessionID)
		if err := resume.edits.apply(); err != nil {
			return core.MaterializedSession{}, err
		}
		if err := store.PublishSessionResumeRebind(rebound, resume.durable.intent.OperationID, *session.ProjectDirectory); err != nil {
			return core.MaterializedSession{}, resume.durable.refusal(err)
		}
		c.State.Sessions.Insert(sessionID, *rebound)
	}
	return c.repairExistingEnvironment(ctx, sessionID, retainedWorkerInstalled{value: staged}, resume, executor, prep, nil)
}

// LifecycleWorker requests a pass outside the session or supplies its result.
// Resume callers that cannot repeat their work use the zero value to stage in place.
// A parked in-place Move requires preparation.
type LifecycleWorker struct {
	Prepared *PreparedWorker
	Request  error
	// CheckoutRequest prepares a live replacement, including its harness and mbx.
	CheckoutRequest error
	// FreshMove marks an in-place Move this daemon started, whose preparation
	// ended its first pass after the hold. The second pass then holds a fence
	// but still owes the source's native summary for a cross-harness handoff,
	// which only a recovered Move skips.
	FreshMove bool
}

func (r *LifecycleWorker) stage(ctx context.Context, c *Controller, id string, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor, kind workerstaging.WorkerFilePreparationKind, history workerstaging.LaunchHistory, directoryChange *core.ResumeDirectoryLaunch) (*workerlaunch.StagedWorkerProfile, error) {
	files := workerstaging.WorkerFilePreparation{Kind: kind, DirectoryChange: directoryChange}
	if p := r.Prepared; p != nil {
		if err := p.checkPlacement(*backend, "session"); err != nil {
			return nil, err
		}
		owner, err := store.Require(ctx, id)
		if err != nil {
			return nil, err
		}
		if directoryChange != nil && p.Launch != nil {
			// The preparation described the old directory. Only its binary
			// and cache are reusable, never the old launch configuration.
			if err := p.installReplacement(owner, executor); err != nil {
				return nil, err
			}
			files.BinaryInstalled, files.CacheInstalled = true, true
			files.WindowsMemorySeedRunner = p.Seed
		} else if err := p.install(owner, executor, &files); err != nil {
			return nil, err
		}
		// Checkout recovery may also need to restore parent data in this pass.
		r.installed()
	}
	profile, err := c.prepareWorkerFilesFor(ctx, id, backend, root, executor, files, history)
	if err != nil {
		return nil, err
	}
	return &profile, nil
}

// A repeated start in the same pass uses the installed binary. The lifecycle
// still owns the original candidate and closes its pin.
func (r *LifecycleWorker) installed() {
	installed := *r.Prepared
	installed.Candidate = nil
	r.Prepared = &installed
}
