// Port of mj-daemon/src/daemon/container_upgrade.rs.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func retainedUpgradePreview(plan *targets.RetainedContainer, session core.SessionRecord) core.ContainerUpgradePreview {
	if plan.ReplacesSettings() {
		return plan.SettingsPreview(session.ID, core.ContainerSettingsChange{
			ResourceAllocation:    session.ResourceAllocation,
			Mounts:                session.AdditionalMounts,
			ForgottenMountSources: nil,
		})
	}
	return plan.Preview(session.ID)
}

// containerUpgradePreviewsEqual is Rust's derived `==` on the two previews:
// an absent list is an empty one, as `Vec` makes it, and an absent option is
// not an empty one.
func containerUpgradePreviewsEqual(a, b *core.ContainerUpgradePreview) bool {
	if a.SessionID != b.SessionID || a.SourceContainerID != b.SourceContainerID ||
		a.CurrentImage != b.CurrentImage || a.CurrentImageID != b.CurrentImageID ||
		a.TargetImage != b.TargetImage || a.Available != b.Available || a.Warning != b.Warning ||
		!slices.Equal(a.RetainedMounts, b.RetainedMounts) {
		return false
	}
	if (a.TargetImageID == nil) != (b.TargetImageID == nil) || (a.TargetImageID != nil && *a.TargetImageID != *b.TargetImageID) {
		return false
	}
	if (a.Settings == nil) != (b.Settings == nil) {
		return false
	}
	if a.Settings == nil {
		return true
	}
	return a.Settings.Equal(*b.Settings)
}

type containerSettingsSave uint8

const (
	containerSettingsDeferred containerSettingsSave = iota + 1
	containerResizePending
	containerResizeApplied
)

// Only the settings writer knows whether the engine applied this edit.
// A later session read could already reflect recovery or a different save.
type containerSettingsResult struct {
	preview *core.ContainerUpgradePreview
	saved   containerSettingsSave
}

type moveResizeConfirmation struct {
	request *core.MoveSessionRequest
	control *LifecycleControl
}

func (move *moveResizeConfirmation) accept(loaded *controller.Controller, label string, write func() error) error {
	var request *core.MoveSessionRequest
	if move != nil {
		request = move.request
	}
	return loaded.AcceptMoveWithExpectedProvider(request, func() error {
		// Waiting for a configuration edit must not hold up handoff.
		admission, err := core.UpgradeActivityUnlessDraining(label)
		if err != nil {
			return err
		}
		defer admission.Release()
		// The probe can outlive its waiter. Both the deferred save and
		// the durable resize must win against cancel before writing.
		if move != nil && move.control != nil && !move.control.GrantCommit() {
			return context.Canceled
		}
		return write()
	})
}

// Apply a resize, save deferred settings or return a replacement preview.
func (r *RuntimeState) setContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange, move *moveResizeConfirmation) (result containerSettingsResult, err error) {
	if move != nil && move.control != nil {
		var finish func(*error)
		ctx, finish = core.CommandExecutorCancellationContext(ctx, move.control.executor(), "container resize")
		defer func() {
			finish(&err)
			if move.control.cancelAccepted() {
				err = core.RefusalPreconditionf("operation cancelled")
			}
		}()
	}
	if err := r.validateContainerSettingsSize(ctx, sessionID, settings.ResourceAllocation); err != nil {
		return containerSettingsResult{}, err
	}
	// The blocking task retains the guards through the final store write
	// even when the caller disconnects.
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (containerSettingsResult, error) {
		if sessionruntime.MoveOwnsSession(sessionID) {
			return containerSettingsResult{}, core.RefusalPreconditionf("This session is moving. Change its container settings after the Move finishes.")
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return containerSettingsResult{}, err
		}
		resize, err := loaded.PlanContainerResize(sessionID, &settings)
		if err != nil {
			return containerSettingsResult{}, err
		}
		if resize == nil {
			if move != nil {
				return containerSettingsResult{}, controller.MoveConfirmationExpired()
			}
			plan, replaces, err := loaded.PlanContainerSettingsReplacement(sessionID, "preview", &settings, executor, r.accountHolds())
			if err != nil {
				return containerSettingsResult{}, err
			}
			if replaces {
				preview := plan.SettingsPreview(sessionID, settings)
				return containerSettingsResult{preview: &preview}, nil
			}
		}
		baseline, err := loaded.ValidateSessionContainerSettings(sessionID, settings.ResourceAllocation, settings.Mounts, executor)
		if err != nil {
			return containerSettingsResult{}, err
		}
		saved, err := r.saveContainerSettings(ctx, sessionID, store.ValidatedContainerSettings{Baseline: baseline, Change: settings}, resize, move)
		return containerSettingsResult{saved: saved}, err
	})
}

func (r *RuntimeState) saveContainerSettings(ctx context.Context, sessionID string, save store.ValidatedContainerSettings, resize *controller.ContainerResize, move *moveResizeConfirmation) (containerSettingsSave, error) {
	if resize != nil {
		foreground, err := r.sessionGate().EnterForegroundWithProgress(ctx, sessionID, "Container settings", nil, r.sessionWait(sessionID))
		if err != nil {
			return 0, err
		}
		defer foreground.Release()
		// A lifecycle can yield foreground between preparation passes.
		if busy, ok := r.sessionLifecycleBusy(sessionID); ok {
			return 0, &busy
		}
	}
	if _, busy := r.containerSettingsSaves.LoadOrStore(sessionID, struct{}{}); busy {
		return 0, core.RefusalPreconditionf("container settings changed while saving; review them and save again")
	}
	defer r.containerSettingsSaves.Delete(sessionID)
	if sessionruntime.MoveOwnsSession(sessionID) {
		return 0, core.RefusalPreconditionf("This session is moving. Change its container settings after the Move finishes.")
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return 0, err
	}
	if move != nil {
		if err := loaded.ConfirmMoveResize(move.request); err != nil {
			return 0, err
		}
	}
	current, err := loaded.PlanContainerResize(sessionID, &save.Change)
	if err != nil {
		return 0, err
	}
	if !reflect.DeepEqual(resize, current) {
		return 0, core.RefusalPreconditionf("container settings changed while saving; review them and save again")
	}
	var update *targets.ContainerResize
	if resize != nil {
		if err := refuseRestartDuringMove(sessionID); err != nil {
			return 0, err
		}
		if err := store.RequireNoContainerSettingsRestart(sessionID); err != nil {
			return 0, err
		}
		if err := store.RequireContainerSettingsBaseline(loaded.State.Sessions.Index(sessionID), save.Baseline); err != nil {
			return 0, err
		}
		update, err = prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(_ context.Context, executor core.CancellableProcessExecutor) (*targets.ContainerResize, error) {
			plan, err := targets.PrepareContainerResize(&resize.Backend, sessionID, resize.Size, executor)
			if err != nil {
				return nil, err
			}
			if err := targets.CheckContainerResizeMemory(plan, executor); err != nil {
				return nil, err
			}
			return plan, nil
		})
		if err != nil && !errors.Is(err, targets.ErrRetainedContainerMissing) {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if update == nil {
		// There is no engine operation for a missing container or a deferred edit.
		if err := move.accept(&loaded, "save container settings", func() error {
			return loaded.SaveValidatedSessionContainerSettings(sessionID, save)
		}); err != nil {
			return 0, err
		}
		return containerSettingsDeferred, r.ReloadController(context.Background())
	}

	// An existing RAM charge already covers a shrink or a CPU-only edit,
	// even on a host that is over its hard limit.
	record := loaded.State.Sessions.Index(sessionID)
	old, known := core.AppliedContainerSettingsOf(record).ResourceAllocation.(core.SessionResourceAllocationContainer)
	var capacity containerAdmission
	if !known || resize.Size.MemoryBytes > old.MemoryBytes {
		capacity, err = r.admitContainerLaunch(ctx, containerLaunch{
			targetID: save.Baseline.TargetTemplateID, allocation: resize.Size,
			sessionID: &sessionID, replaced: map[string]struct{}{sessionID: {}},
		})
		if err != nil {
			return 0, err
		}
		defer capacity.Drop()
		if err := capacity.validateDestination(&loaded.Config, save.Baseline.TargetTemplateID); err != nil {
			return 0, err
		}
	}
	pending := core.PendingContainerResize{ContainerID: update.ContainerID(), Change: save.Change}
	err = move.accept(&loaded, "record container resize", func() error {
		return store.BeginContainerResize(sessionID, save.Baseline, resize.Size, pending)
	})
	if err != nil {
		return 0, err
	}
	// Drop observes the writer's publication under the same owner lock
	// that admits launches, so the pending size already covers the lease.
	capacity.Drop()
	if err := r.ReloadController(context.Background()); err != nil {
		// The edit is already durable. Settlement will refresh the cache again.
		slog.Warn("could not refresh controller after recording container resize, continuing with saved edit", "session_id", sessionID, "error", err)
	}
	return r.reconcileContainerResize(&loaded, record, pending, resize.Size, update)
}

// On startup, recover the recorded edit, not the current target defaults.
// A lapsed handoff also resumes here if the upgrading client went away.
func (r *RuntimeState) resumeContainerResize(sessionID string) {
	goLogged("recover container resize", func() {
		ctx := r.shutdown
		if ctx == nil {
			ctx = context.Background()
		}
		if !core.UpgradeGate().WaitAfterDraining(ctx) {
			return
		}
		if err := r.recoverContainerResize(ctx, sessionID); err != nil && !isUpgradeHandoffRefusal(err) {
			slog.Error("could not recover container resize", "session_id", sessionID, "error", errorChainText(err))
		}
	})
}

func (r *RuntimeState) recoverContainerResize(ctx context.Context, sessionID string) error {
	foreground, err := r.sessionGate().EnterForegroundWithProgress(ctx, sessionID, "Container settings", nil, r.sessionWait(sessionID))
	if err != nil {
		return err
	}
	defer foreground.Release()
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return err
	}
	record := loaded.State.Sessions.GetShared(sessionID)
	pending := record.PendingContainerResize()
	if pending == nil {
		return nil
	}
	size := record.TargetRuntime.ContainerSettings.UnconfirmedResize
	if size == nil {
		return errors.New("pending container resize has no target size")
	}
	_, err = r.reconcileContainerResize(&loaded, record, *pending, *size, nil)
	return err
}

func prepareResizeReplay(loaded *controller.Controller, record *core.SessionRecord, id string, size core.SessionResourceAllocationContainer, executor core.CommandExecutor) (*targets.ContainerResize, error) {
	backend, err := targets.BackendLocator(record.Target, record, &loaded.Config)
	if err != nil {
		return nil, err
	}
	return targets.PreparePendingContainerResize(&backend, record.ID, id, size, executor)
}

// The foreground hold serializes this container. Only local transactions
// hold upgrade admission. A closed gate leaves the edit to the next daemon.
func (r *RuntimeState) reconcileContainerResize(loaded *controller.Controller, record *core.SessionRecord, pending core.PendingContainerResize, size core.SessionResourceAllocationContainer, update *targets.ContainerResize) (containerSettingsSave, error) {
	sessionID := record.ID
	replay := update == nil
	run, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, stop := cancelOnDrain(run, cancel)
	defer stop()
	engine := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(run).WithShutdownCancellation(r.shutdown)
	var err error
	discard := replay && (!core.SessionOwnsContainer(record) || !core.ContainerSettingsUpgradeSupported(record))
	if discard {
		err = core.RefusalPreconditionf("The session no longer owns a supported container. The pending size change was discarded.")
	} else if replay {
		update, err = prepareResizeReplay(loaded, record, pending.ContainerID, size, engine)
	}
	if err == nil {
		// The preflight sample can go stale during persistence and reload.
		err = targets.CheckContainerResizeMemory(update, engine)
	}
	dispatched := err == nil
	if dispatched {
		err = targets.ApplyContainerResize(update, engine)
	}
	if run.Err() != nil || core.UpgradeIsDraining() || engine.ShutdownInterrupted() {
		// Already accepted. A daemon_handoff refusal would replay the HTTP request.
		if !engine.ShutdownInterrupted() {
			r.resumeContainerResize(sessionID)
		}
		return containerResizePending, nil
	}
	admission, admitErr := core.UpgradeActivity("settle container resize")
	if admitErr != nil {
		return containerResizePending, nil // The gate closed after dispatch.
	}
	defer admission.Release()
	missing := errors.Is(err, targets.ErrRetainedContainerMissing)
	if err != nil && !missing {
		// A failed first sample sent no update. On replay the previous
		// daemon may already have sent one to this container.
		notice, specific := core.RefusalOf(err)
		if !specific || dispatched {
			notice = core.RefusalPreconditionf("The container size change could not be confirmed. Save the settings again.")
		} else {
			err = nil // The refusal itself explains the failure.
		}
		return 0, r.failContainerResize(record, pending, store.ContainerResizeFailure{
			Notice: notice, Unconfirmed: dispatched || (replay && !discard),
		}, err)
	}
	save := store.ValidatedContainerSettings{
		Baseline: store.ContainerSettingsBaselineOf(record), Change: pending.Change,
		CompletingContainerID: pending.ContainerID,
	}
	saved := containerSettingsDeferred
	if !missing {
		saved = containerResizeApplied
		save.AppliedSize = size
		if replay {
			// An orphan can still set this same size. Keep later different
			// sizes on the replacement path until this immutable ID retires.
			save.UnconfirmedResize = &size
		}
	}
	if err := loaded.SaveValidatedSessionContainerSettings(sessionID, save); err != nil {
		if missing {
			return 0, r.failContainerResize(record, pending, store.ContainerResizeFailure{
				Notice: core.RefusalPreconditionf("The container is gone and the new size could not be saved. Save the settings again."),
			}, err)
		}
		return 0, r.failContainerResize(record, pending, store.ContainerResizeFailure{
			Notice:      core.RefusalPreconditionf("The container limits changed, but the new size could not be saved. Save the settings again."),
			Unconfirmed: true,
		}, err)
	}
	return saved, r.ReloadController(context.Background())
}

func (r *RuntimeState) failContainerResize(record *core.SessionRecord, pending core.PendingContainerResize, failure store.ContainerResizeFailure, cause error) error {
	sessionID := record.ID
	// Publish independently of the HTTP waiter, which can leave at any time.
	if err := store.EndContainerResize(sessionID, pending, failure); err != nil {
		slog.Error("could not persist container resize failure", "session_id", sessionID, "error", err, "failure", errorChainText(cause))
		cause = errors.Join(cause, err)
	} else {
		if err := r.ReloadController(context.Background()); err != nil {
			slog.Error("could not refresh controller after container resize failure", "session_id", sessionID, "error", err)
			cause = errors.Join(cause, err)
		}
		if record.State.HasRelayActor() {
			// A parked worker gets its queued notice on resume.
			spawnPendingNoticeDelivery(r, sessionID)
		}
	}
	return failure.Notice.Wrap(cause)
}

func (r *RuntimeState) PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (core.ContainerUpgradePreview, error) {
		intent, session, found, err := store.LoadRestartAndSession(sessionID)
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		if err := refuseAfterTeardown(sessionID); err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		if found && intent.ContainerUpgrade != nil {
			return retainedUpgradePreview(intent.ContainerUpgrade, session), nil
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		plan, err := loaded.PlanContainerUpgrade(sessionID, "preview", executor, r.accountHolds())
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		return plan.Preview(sessionID), nil
	})
}

// planConfirmedUpgrade plans the upgrade that selection confirmed, to a new
// image or to new settings, and refuses when the container, its image or its
// settings have changed since, or the session's account is held
// (accountHolds). It starts nothing.
func planConfirmedUpgrade(loaded *controller.Controller, operationID string, selection *core.ContainerUpgradePreview, executor core.CommandExecutor, accountHolds controller.AccountHolds) (targets.RetainedContainer, error) {
	settings := selection.Settings
	if settings == nil {
		plan, err := loaded.PlanContainerUpgrade(selection.SessionID, operationID, executor, accountHolds)
		if err != nil {
			return targets.RetainedContainer{}, err
		}
		if preview := plan.Preview(selection.SessionID); !containerUpgradePreviewsEqual(&preview, selection) {
			return targets.RetainedContainer{}, core.RefusalPreconditionf("The container or image selection changed since you confirmed it. Refresh the upgrade preview.").Final()
		}
		return plan, nil
	}
	plan, replaces, err := loaded.PlanContainerSettingsReplacement(selection.SessionID, operationID, settings, executor, accountHolds)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	if !replaces {
		return targets.RetainedContainer{}, core.RefusalPreconditionf("The container settings or their preservation check changed since you confirmed them. Review the settings again.").Final()
	}
	if preview := plan.SettingsPreview(selection.SessionID, *settings); !containerUpgradePreviewsEqual(&preview, selection) {
		return targets.RetainedContainer{}, core.RefusalPreconditionf("The container or its settings changed since you confirmed them. Review the settings again.").Final()
	}
	return plan, nil
}

// Only Destroy can continue after teardown. A committed upgrade that
// has not begun teardown can still be retried.
func refuseAfterTeardown(sessionID string) error {
	hold, err := store.SessionRecoveryHold(sessionID)
	if err != nil || !hold.DestroyOnly() {
		return err
	}
	refusal, _ := hold.Refusal(sessionID, nil)
	return refusal
}

// selectionForRetainedPreview is the selection without the settings dialog's
// forget list, which a recorded intent cannot reproduce. Only the comparison
// with the retained preview ignores it; the request key keeps it.
func selectionForRetainedPreview(selection core.ContainerUpgradePreview) core.ContainerUpgradePreview {
	if selection.Settings != nil {
		settings := *selection.Settings
		settings.ForgottenMountSources = nil
		selection.Settings = &settings
	}
	return selection
}

// containerUpgradeBeforeAcceptance runs before validating an existing intent
// or after recording a new one. It gets the acceptance sender,
// so a test can count the requests that wait on the acceptance.
var containerUpgradeBeforeAcceptance func(sessionID string, accepted *async.WatchSender[*async.Result[struct{}]])

// Acceptance returns only after the selection is durable. The lifecycle
// continues independently of the caller and of daemon handoff while idle.
func (r *RuntimeState) UpgradeContainer(ctx context.Context, request core.ContainerUpgradeRequest) error {
	if !request.AcknowledgeWritableLayerLoss {
		return core.RefusalUnusablef("A container upgrade needs your acknowledgment that state in the container's writable layer may be lost.")
	}
	sessionID := request.Selection.SessionID
	type loadedRestart struct {
		intent  store.SessionRestartIntent
		session core.SessionRecord
		found   bool
	}
	loaded, err := blocking(ctx, func() (loadedRestart, error) {
		intent, session, found, err := store.LoadRestartAndSession(sessionID)
		if err != nil {
			return loadedRestart{}, err
		}
		if err := refuseAfterTeardown(sessionID); err != nil {
			return loadedRestart{}, err
		}
		return loadedRestart{intent: intent, session: session, found: found}, nil
	})
	if err != nil {
		return err
	}
	var settings *core.ContainerSettingsChange
	if request.Selection.Settings != nil {
		copied := *request.Selection.Settings
		settings = &copied
	}
	var existing *store.SessionRestartIntent
	var start lifecycleStart
	var operationID string
	if loaded.found {
		owned := loaded.intent.ContainerUpgrade != nil
		var retained core.ContainerUpgradePreview
		if owned {
			retained = retainedUpgradePreview(loaded.intent.ContainerUpgrade, loaded.session)
		}
		selection := selectionForRetainedPreview(request.Selection)
		if !owned || !containerUpgradePreviewsEqual(&retained, &selection) {
			return core.RefusalPreconditionf("Another Restart or upgrade already owns this environment.").Final()
		}
		existing = &loaded.intent
		start = lifecycleStartRequest(restartIntentRequestKey(existing.OperationID), nil, nil)
		if existing.Phase == store.SessionRestartPhaseRecreatingContainer {
			start.phase = lifecyclePhaseRetiringContainer{}
		}
	} else {
		if settings == nil && !request.Selection.Available {
			return core.RefusalPreconditionf("The container already uses the selected image.").Final()
		}
		// The upgrade reserves a live worker, and a parked session has none. Wake
		// it before the intent exists, so a failed wake leaves none behind. The
		// hold keeps the session from parking until the upgrade is accepted. A
		// session that housekeeping suspended is not woken; admission refuses it.
		release := r.HoldSessionInput(sessionID)
		defer release()
		// This request holds handoff admission until it answers, so a handoff
		// stops all of it that comes before acceptance. A wake it leaves behind
		// goes on by itself.
		if _, err := prepareBeforeAdmission(ctx, nil, nil, 0, func(ctx context.Context, executor core.CancellableProcessExecutor) (struct{}, error) {
			if _, waking, err := r.settleBeforeWake(ctx, sessionID); err != nil || !waking {
				return struct{}{}, err
			}
			// A stale confirmation is refused before it starts anything.
			if settings != nil {
				if err := r.validateContainerSettingsSize(ctx, sessionID, settings.ResourceAllocation); err != nil {
					return struct{}{}, err
				}
			}
			current, err := controller.ControllerLoad()
			if err != nil {
				return struct{}{}, err
			}
			if _, err := planConfirmedUpgrade(&current, "preview", &request.Selection, executor, r.accountHolds()); err != nil {
				return struct{}{}, err
			}
			// An ordinary wake would release a failed Move's hold on this
			// container, and with it the capture that a retry restores.
			_, err = r.wakeParkedSession(ctx, sessionID, true)
			return struct{}{}, err
		}); err != nil {
			return err
		}
		encodedSelection, err := core.SerdeJSON(request.Selection)
		if err != nil {
			return err
		}
		operationID, err = core.NewCommandID("container-upgrade")
		if err != nil {
			return err
		}
		start = lifecycleStartRequest(string(encodedSelection), nil, nil)
		key := restartIntentRequestKey(operationID)
		start.upgradeRetryKey = &key
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	operation, err := r.admitPreparedLifecycle(ctx, sessionID, lifecycleKindUpgradeContainer, start, acceptance,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
			// The acceptance sender ends with the work: a callback that fails
			// before acceptance publishes its failure through the lifecycle's
			// result watch.
			defer accepted.Close()
			if existing != nil && containerUpgradeBeforeAcceptance != nil {
				containerUpgradeBeforeAcceptance(sessionID, accepted)
			}
			cancelled := control.Cancelled
			// A new upgrade must not record an intent it cannot carry out. One
			// already recorded owns the environment and is retried, unless a
			// teardown began under it. A Destroy holds the lifecycle from
			// BeginSessionDestroy to its end, so it cannot begin after this.
			// The intent is read again here, because it can have advanced or
			// ended before admission; the lifecycle's phase came from the
			// earlier read, so a changed phase is refused too. A held upgrade
			// is answered with its Destroy refusal whatever else changed.
			recorded := existing
			if existing != nil {
				current, err := blocking(ctx, func() (*store.SessionRestartIntent, error) {
					current, hold, err := store.RestartWithRecoveryHold(sessionID)
					if err != nil {
						return nil, err
					}
					if hold.DestroyOnly() {
						refusal, _ := hold.Refusal(sessionID, nil)
						return nil, refusal
					}
					if current == nil || current.ContainerUpgrade == nil || current.OperationID != existing.OperationID || current.Phase != existing.Phase {
						return nil, core.RefusalPreconditionf("The container upgrade changed while this request waited. Retry the upgrade.")
					}
					return current, nil
				})
				if err != nil {
					return nil, err
				}
				recorded = current
			} else {
				if _, err := blocking(ctx, func() (struct{}, error) {
					current, err := store.ReadDurableSessionRecord(sessionID)
					if err != nil {
						return struct{}{}, err
					}
					if err := controller.RefuseRestartOfState(current); err != nil {
						return struct{}{}, err
					}
					return struct{}{}, refuseRestartDuringMove(sessionID)
				}); err != nil {
					return nil, err
				}
			}
			if settings != nil {
				if err := state.validateContainerSettingsSize(ctx, sessionID, settings.ResourceAllocation); err != nil {
					return nil, err
				}
			}
			intent, err := blocking(ctx, func() (store.SessionRestartIntent, error) {
				if recorded != nil {
					return *recorded, nil
				}
				current, err := controller.ControllerLoad()
				if err != nil {
					return store.SessionRestartIntent{}, err
				}
				plan, err := planConfirmedUpgrade(&current, operationID, &request.Selection, control.executor(), state.accountHolds())
				if err != nil {
					return store.SessionRestartIntent{}, err
				}
				var validated *store.ValidatedContainerSettings
				if settings != nil {
					// planConfirmedUpgrade validated the settings against
					// this record; the intent's write must still find it.
					validated = &store.ValidatedContainerSettings{
						Change:   *settings,
						Baseline: store.ContainerSettingsBaselineOf(current.State.Sessions.Index(sessionID)),
					}
					if template, ok := current.Config.Targets[validated.Baseline.TargetTemplateID]; ok {
						if host, hosted := core.MountHistoryHost(template); hosted {
							validated.MountHistoryHost = &host
						}
					}
				}
				return store.BeginContainerUpgrade(sessionID, operationID, cancelled, plan, validated)
			})
			if err != nil {
				return nil, err
			}
			if existing == nil && containerUpgradeBeforeAcceptance != nil {
				containerUpgradeBeforeAcceptance(sessionID, accepted)
			}
			if err := state.bindRestartIntent(sessionID, intent.OperationID); err != nil {
				return nil, err
			}
			accepted.SendReplace(&async.Result[struct{}]{})
			return state.restartAdmitted(ctx, &sessionAdmission, sessionID, control, intent)
		})
	if err != nil {
		accepted.Close()
		acceptance.Close()
		return err
	}
	defer operation.result.Close()
	defer operation.acceptance.Close()
	if operation.acceptance.SameChannel(acceptance) {
		// Only the request that registered the work monitors its result.
		result := operation.result.Clone()
		goLogged("container upgrade result", func() {
			defer result.Close()
			// The outcome is the lifecycle's to report: it logs a failure,
			// records it on the session and tells the conversation, and logs
			// a cancellation or a yield to a daemon handoff on its own.
			_, _ = runtimeStateWaitLifecycleResult(context.Background(), result)
			r.removeCompletedLifecycle(result)
		})
	} else {
		accepted.Close()
		acceptance.Close()
	}
	_, err = operation.confirmAcceptance(ctx)
	return err
}
