// Port of mj-daemon/src/daemon/container_upgrade.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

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
	left, right := a.Settings, b.Settings
	if !reflect.DeepEqual(left.ResourceAllocation, right.ResourceAllocation) || !slices.Equal(left.Mounts, right.Mounts) {
		return false
	}
	return slices.Equal(left.ForgottenMountSources, right.ForgottenMountSources)
}

// Apply a resize, save deferred settings or return a replacement preview.
func (r *RuntimeState) setContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	if err := r.validateContainerSettingsSize(ctx, sessionID, settings.ResourceAllocation); err != nil {
		return core.ContainerUpgradePreview{}, false, err
	}
	// The blocking task owns the guards. After cancellation it still
	// reconciles any engine mutation before releasing capacity.
	preview, err := processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (*core.ContainerUpgradePreview, error) {
		if sessionruntime.MoveOwnsSession(sessionID) {
			return nil, core.RefusalPreconditionf("This session is moving. Change its container settings after the Move finishes.")
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		resize, err := loaded.PlanContainerResize(sessionID, &settings)
		if err != nil {
			return nil, err
		}
		if resize == nil {
			plan, replaces, err := loaded.PlanContainerSettingsReplacement(sessionID, "preview", &settings, executor, r.accountHolds())
			if err != nil {
				return nil, err
			}
			if replaces {
				preview := plan.SettingsPreview(sessionID, settings)
				return &preview, nil
			}
		}
		baseline, err := loaded.ValidateSessionContainerSettings(sessionID, settings.ResourceAllocation, settings.Mounts, executor)
		if err != nil {
			return nil, err
		}
		return nil, r.saveContainerSettings(ctx, sessionID, store.ValidatedContainerSettings{Baseline: baseline, Change: settings}, resize, executor)
	})
	if preview != nil {
		return *preview, true, nil
	}
	return core.ContainerUpgradePreview{}, false, err
}

func (r *RuntimeState) saveContainerSettings(ctx context.Context, sessionID string, save store.ValidatedContainerSettings, resize *controller.ContainerResize, executor *core.CancellableProcessExecutor) error {
	if resize != nil {
		foreground, err := r.sessionGate().EnterForegroundWithProgress(ctx, sessionID, "Container settings", nil, r.sessionWait(sessionID))
		if err != nil {
			return err
		}
		defer foreground.Release()
		// A lifecycle can yield foreground between preparation passes.
		if busy, ok := r.sessionLifecycleBusy(sessionID); ok {
			return &busy
		}
	}
	if _, busy := r.containerSettingsSaves.LoadOrStore(sessionID, struct{}{}); busy {
		return core.RefusalPreconditionf("container settings changed while saving; review them and save again")
	}
	defer r.containerSettingsSaves.Delete(sessionID)
	if sessionruntime.MoveOwnsSession(sessionID) {
		return core.RefusalPreconditionf("This session is moving. Change its container settings after the Move finishes.")
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return err
	}
	var update *targets.ContainerResize
	if resize != nil {
		if err := refuseRestartDuringMove(sessionID); err != nil {
			return err
		}
		if err := store.RequireNoContainerSettingsRestart(sessionID); err != nil {
			return err
		}
		current, err := loaded.PlanContainerResize(sessionID, &save.Change)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(resize, current) {
			return core.RefusalPreconditionf("container settings changed while saving; review them and save again")
		}
		if err := store.RequireContainerSettingsBaseline(loaded.State.Sessions.Index(sessionID), save.Baseline); err != nil {
			return err
		}
		update, err = prepareWindowsBeforeAdmission(ctx, r.shutdown, nil, 0, false, func(_ context.Context, executor core.CancellableProcessExecutor) (*targets.ContainerResize, error) {
			return targets.PrepareContainerResize(&resize.Backend, sessionID, resize.Size, executor)
		})
		if err != nil && !errors.Is(err, targets.ErrRetainedContainerMissing) {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var outcome error
	admit := core.UpgradeActivityUnlessDraining
	if update != nil && !update.AlreadyApplied {
		capacity, err := r.admitContainerLaunch(ctx, containerLaunch{
			targetID: save.Baseline.TargetTemplateID, allocation: resize.Size,
			sessionID: &sessionID, replaced: map[string]struct{}{sessionID: {}},
		})
		if err != nil {
			return err
		}
		defer capacity.Drop()
		if err := capacity.validateDestination(&loaded.Config, save.Baseline.TargetTemplateID); err != nil {
			return err
		}
		save.AppliedSize, outcome = r.applyContainerResize(ctx, executor, update, resize)
		if save.AppliedSize == nil {
			return outcome
		}
		if outcome != nil {
			// Record the capacity charge without accepting the failed edit.
			save.Change = core.ContainerSettingsChange{ResourceAllocation: save.Baseline.ResourceAllocation, Mounts: save.Baseline.Mounts}
		}
		// A drain can defer an ordinary save, but we must publish an
		// engine mutation even when handoff has started waiting.
		admit = core.UpgradeActivity
	} else if update != nil {
		save.AppliedSize = resize.Size
	}
	admission, err := admit("save container settings")
	if err == nil {
		defer admission.Release()
		err = loaded.SaveValidatedSessionContainerSettings(sessionID, save)
	}
	if err != nil {
		if save.AppliedSize != nil {
			return errors.Join(outcome, fmt.Errorf("container limits may have changed but saving the applied size failed: %w", err))
		}
		return err
	}
	return errors.Join(outcome, r.ReloadController(context.Background()))
}

// applyContainerResize returns a size to publish only if the engine accepted
// the update or the outcome needs reconciliation. A rejection writes nothing.
func (r *RuntimeState) applyContainerResize(ctx context.Context, executor *core.CancellableProcessExecutor, update *targets.ContainerResize, resize *controller.ContainerResize) (core.SessionResourceAllocation, error) {
	if core.UpgradeIsDraining() {
		return nil, core.UpgradeHandoffWaitingRefusal()
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	_, stop := cancelOnDrain(run, cancel)
	defer stop()
	uncertain, err := targets.ApplyContainerResize(update, executor.WithCancellation(run).WithShutdownCancellation(r.shutdown))
	if err == nil {
		return resize.Size, nil
	}
	if !uncertain {
		return nil, err
	}

	// A disconnected client no longer owns the readback. The same resource
	// probe budget applies, and shutdown still interrupts the inspection.
	if !core.UpgradeIsDraining() && (r.shutdown == nil || r.shutdown.Err() == nil) {
		observed, inspectErr := prepareWindowsBeforeAdmission(context.WithoutCancel(ctx), r.shutdown, nil, resourcePollTimeout, false, func(_ context.Context, probe core.CancellableProcessExecutor) (core.SessionResourceAllocationContainer, error) {
			return targets.InspectContainerSize(update, probe)
		})
		if inspectErr == nil {
			if observed == resize.Size {
				return observed, nil
			}
			return observed, fmt.Errorf("container update failed, recorded observed limits of %d CPUs and %d bytes: %w", observed.Cpus, observed.MemoryBytes, err)
		}
		err = errors.Join(err, fmt.Errorf("verify container size: %w", inspectErr))
	}

	// Keep charging the larger value of each resource until a later save
	// can check what the engine actually applied.
	charge := core.SessionResourceAllocationContainer{
		Cpus:        max(resize.Applied.Cpus, resize.Size.Cpus),
		MemoryBytes: max(resize.Applied.MemoryBytes, resize.Size.MemoryBytes),
	}
	if charge == resize.Applied {
		return nil, err
	}
	return charge, fmt.Errorf("could not confirm container limits, reserving %d CPUs and %d bytes: %w", charge.Cpus, charge.MemoryBytes, err)
}

func (r *RuntimeState) PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (core.ContainerUpgradePreview, error) {
		intent, session, found, err := store.LoadRestartAndSession(sessionID)
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		if found && intent.ContainerUpgrade != nil {
			if err := refuseHeldContainerUpgrade(sessionID); err != nil {
				return core.ContainerUpgradePreview{}, err
			}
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

// refuseHeldContainerUpgrade refuses a person's action on a session whose
// teardown began under a kept container upgrade, because only Destroy can go on
// from there.
func refuseHeldContainerUpgrade(sessionID string) error {
	held, err := store.HeldContainerUpgrade(sessionID)
	if err != nil || !held {
		return err
	}
	return core.HeldContainerUpgradeRefusal(sessionID)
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
		// A held upgrade is answered with its Destroy refusal whatever
		// selection the request names.
		if found && intent.ContainerUpgrade != nil {
			if err := refuseHeldContainerUpgrade(sessionID); err != nil {
				return loadedRestart{}, err
			}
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
		if _, err := prepareWindowsBeforeAdmission(ctx, nil, nil, 0, false, func(ctx context.Context, executor core.CancellableProcessExecutor) (struct{}, error) {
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
					current, held, err := store.ContainerUpgradeHold(sessionID)
					if err != nil {
						return nil, err
					}
					if held {
						return nil, core.HeldContainerUpgradeRefusal(sessionID)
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
