// Port of mj-daemon/src/daemon/container_upgrade.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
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
			ResourceAllocation: session.ResourceAllocation,
			Mounts:             session.AdditionalMounts,
			MountHistory:       nil,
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
	if (left.MountHistory == nil) != (right.MountHistory == nil) {
		return false
	}
	return left.MountHistory == nil || slices.Equal(*left.MountHistory, *right.MountHistory)
}

// Save deferred settings or return the confirmation for applying them now.
func (r *RuntimeState) setContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	if err := r.validateContainerSettingsSize(ctx, sessionID, settings.ResourceAllocation); err != nil {
		return core.ContainerUpgradePreview{}, false, err
	}
	cancelled := new(atomic.Bool)
	executor := core.NewCancellableProcessExecutor(cancelled)
	// Host checks can be cancelled with the request: the preparation stops
	// when this function returns for any reason, as Rust's guard drops.
	cancelPreparation := executor.CancelOnDrop()
	defer cancelPreparation.Cancel()
	type prepared struct {
		plan *targets.RetainedContainer
		err  error
	}
	preparing := core.SpawnBlockingIn(ctx, func() prepared {
		if sessionruntime.MoveOwnsSession(sessionID) {
			return prepared{err: errors.New("session is moving; change container settings after Move finishes")}
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return prepared{err: err}
		}
		plan, replaces, err := loaded.PlanContainerSettingsReplacement(sessionID, "preview", &settings, executor)
		if err != nil {
			return prepared{err: err}
		}
		if !replaces {
			return prepared{err: loaded.ValidateSessionContainerSettings(sessionID, settings.ResourceAllocation, settings.Mounts, executor)}
		}
		return prepared{plan: &plan}
	})
	outcome, err := preparing.Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return core.ContainerUpgradePreview{}, false, ctx.Err()
		}
		return core.ContainerUpgradePreview{}, false, fmt.Errorf("container settings preparation task panicked: %w", err)
	}
	if outcome.err != nil {
		return core.ContainerUpgradePreview{}, false, outcome.err
	}
	if outcome.plan != nil {
		return outcome.plan.SettingsPreview(sessionID, settings), true, nil
	}

	// Host checks can be cancelled with the request. Once we accept the
	// local save, finish its publication even if the requester leaves.
	admission, err := core.UpgradeActivityUnlessDraining("save deferred container settings")
	if err != nil {
		return core.ContainerUpgradePreview{}, false, err
	}
	saving := core.Spawn(func() error {
		defer admission.Release()
		background := context.Background()
		persisted, err := core.SpawnBlocking(func() error {
			if sessionruntime.MoveOwnsSession(sessionID) {
				return errors.New("session is moving; change container settings after Move finishes")
			}
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return err
			}
			return loaded.SaveValidatedSessionContainerSettings(sessionID, settings.ResourceAllocation, settings.Mounts, settings.MountHistory)
		}).Join(background)
		if err != nil {
			return fmt.Errorf("container settings persistence task panicked: %w", err)
		}
		if persisted != nil {
			return persisted
		}
		return r.ReloadController(background)
	})
	saved, err := saving.Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The save goes on without its requester.
			return core.ContainerUpgradePreview{}, false, ctx.Err()
		}
		return core.ContainerUpgradePreview{}, false, fmt.Errorf("container settings save task panicked: %w", err)
	}
	return core.ContainerUpgradePreview{}, false, saved
}

func (r *RuntimeState) PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (core.ContainerUpgradePreview, error) {
		intent, session, found, err := store.LoadRestartAndSession(sessionID)
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		if found && intent.ContainerUpgrade != nil {
			if err := refuseUpgradeAfterTeardownBegan(sessionID, &intent); err != nil {
				return core.ContainerUpgradePreview{}, err
			}
			return retainedUpgradePreview(intent.ContainerUpgrade, session), nil
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		plan, err := loaded.PlanContainerUpgrade(sessionID, "preview", executor)
		if err != nil {
			return core.ContainerUpgradePreview{}, err
		}
		return plan.Preview(sessionID), nil
	})
}

// planConfirmedUpgrade plans the upgrade that selection confirmed, to a new
// image or to new settings, and refuses when the container, its image or its
// settings have changed since. It starts nothing.
func planConfirmedUpgrade(loaded *controller.Controller, operationID string, selection *core.ContainerUpgradePreview, executor core.CommandExecutor) (targets.RetainedContainer, error) {
	settings := selection.Settings
	if settings == nil {
		plan, err := loaded.PlanContainerUpgrade(selection.SessionID, operationID, executor)
		if err != nil {
			return targets.RetainedContainer{}, err
		}
		if preview := plan.Preview(selection.SessionID); !containerUpgradePreviewsEqual(&preview, selection) {
			return targets.RetainedContainer{}, errors.New("container or image selection changed since confirmation; refresh the upgrade preview")
		}
		return plan, nil
	}
	plan, replaces, err := loaded.PlanContainerSettingsReplacement(selection.SessionID, operationID, settings, executor)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	if !replaces {
		return targets.RetainedContainer{}, errors.New("container settings or preservation preflight changed; review settings again")
	}
	if preview := plan.SettingsPreview(selection.SessionID, *settings); !containerUpgradePreviewsEqual(&preview, selection) {
		return targets.RetainedContainer{}, errors.New("container or settings changed since confirmation; review settings again")
	}
	return plan, nil
}

// refuseUpgradeAfterTeardownBegan refuses a person's retry of a recorded
// upgrade that startup would hold, because only Destroy can go on from there.
func refuseUpgradeAfterTeardownBegan(sessionID string, intent *store.SessionRestartIntent) error {
	saved, err := store.LoadState()
	if err != nil {
		return err
	}
	session := saved.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	kind, _ := saved.CloseKinds.Get(sessionID)
	begun, err := upgradeTeardownBegun(session, kind, intent)
	if err != nil || !begun {
		return err
	}
	return core.RefusalPreconditionf("Cleanup of this session has begun, so its container upgrade cannot be retried. Finish removing the session with `mj destroy --session %s`.", sessionID).Final()
}

// upgradeSelectionIdentity excludes the settings dialog's suggested mount
// history, which a retry rebuilt from the recorded intent cannot carry.
// Keep the caller's settings intact for planning and saving the history.
func upgradeSelectionIdentity(selection core.ContainerUpgradePreview) core.ContainerUpgradePreview {
	if selection.Settings != nil {
		settings := *selection.Settings
		settings.MountHistory = nil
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
		return errors.New("container upgrade requires acknowledgment that writable-layer state may be lost")
	}
	sessionID := request.Selection.SessionID
	identity := upgradeSelectionIdentity(request.Selection)
	encodedSelection, err := core.SerdeJSON(identity)
	if err != nil {
		return err
	}
	requestKey := string(encodedSelection)
	type loadedRestart struct {
		intent  store.SessionRestartIntent
		session core.SessionRecord
		found   bool
	}
	loaded, err := blocking(ctx, func() (loadedRestart, error) {
		intent, session, found, err := store.LoadRestartAndSession(sessionID)
		return loadedRestart{intent: intent, session: session, found: found}, err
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
	if loaded.found {
		owned := loaded.intent.ContainerUpgrade != nil
		var retained core.ContainerUpgradePreview
		if owned {
			retained = retainedUpgradePreview(loaded.intent.ContainerUpgrade, loaded.session)
		}
		if !owned || !containerUpgradePreviewsEqual(&retained, &identity) {
			return errors.New("another Restart or upgrade already owns this environment")
		}
		// A retry is told success without admission only when a join would
		// tell it the same: the running upgrade can still be joined and has
		// published its acceptance without an error. The acceptance watch is
		// the one owner of "accepted". Until it is published the upgrade can
		// still be refused, or be cancelled, so the retry goes through
		// admission, joins it and shares its answer. Recovery and retirement
		// register without a watch, which admission treats as accepted already.
		alreadyAccepted := withOwner(r, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[sessionID]
			if !ok || active.kind != lifecycleKindUpgradeContainer || !active.isJoinable() {
				return false
			}
			acceptance := active.acceptance.Borrow()
			return acceptance != nil && acceptance.Err == nil
		})
		if alreadyAccepted {
			return nil
		}
		existing = &loaded.intent
	} else {
		if settings == nil && !request.Selection.Available {
			return errors.New("this container already uses the selected image")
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
			if _, err := planConfirmedUpgrade(&current, "preview", &request.Selection, executor); err != nil {
				return struct{}{}, err
			}
			// An ordinary wake would release a failed Move's hold on this
			// container, and with it the capture that a retry restores.
			_, err = r.wakeParkedSession(ctx, sessionID, true)
			return struct{}{}, err
		}); err != nil {
			return err
		}
	}
	var phase lifecyclePhase = lifecyclePhaseExecuting{}
	if existing != nil && existing.Phase == store.SessionRestartPhaseRecreatingContainer {
		phase = lifecyclePhaseRetiringContainer{}
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	start := lifecycleStartRequest(requestKey, nil, nil)
	start.phase = phase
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
					current, err := store.LoadSessionRestart(sessionID)
					if err != nil {
						return nil, err
					}
					if current != nil && current.ContainerUpgrade != nil {
						if err := refuseUpgradeAfterTeardownBegan(sessionID, current); err != nil {
							return nil, err
						}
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
				operationID, err := core.NewCommandID("container-upgrade")
				if err != nil {
					return store.SessionRestartIntent{}, err
				}
				current, err := controller.ControllerLoad()
				if err != nil {
					return store.SessionRestartIntent{}, err
				}
				plan, err := planConfirmedUpgrade(&current, operationID, &request.Selection, control.executor())
				if err != nil {
					return store.SessionRestartIntent{}, err
				}
				if settings != nil {
					if template, ok := current.Config.Targets[current.State.Sessions.Index(sessionID).TargetTemplateID]; ok {
						if host, hosted := core.MountHistoryHost(template); hosted {
							if settings.MountHistory != nil {
								if err := store.ReplaceMountHistory(host, *settings.MountHistory); err != nil {
									return store.SessionRestartIntent{}, err
								}
							}
							if err := store.RememberMountSources(host, settings.Mounts); err != nil {
								return store.SessionRestartIntent{}, err
							}
						}
					}
				}
				return store.BeginContainerUpgrade(sessionID, operationID, cancelled, plan, settings)
			})
			if err != nil {
				return nil, err
			}
			if err := state.bindRestartIntent(sessionID, intent.OperationID); err != nil {
				return nil, err
			}
			if existing == nil && containerUpgradeBeforeAcceptance != nil {
				containerUpgradeBeforeAcceptance(sessionID, accepted)
			}
			accepted.SendReplace(&async.Result[struct{}]{})
			return state.restartAdmitted(ctx, &sessionAdmission, sessionID, control, intent)
		})
	if err != nil {
		return err
	}
	runtime := r
	result := operation.result.Clone()
	goLogged("container upgrade result", func() {
		defer result.Close()
		if _, err := runtimeStateWaitLifecycleResult(context.Background(), result); err != nil {
			slog.Warn("container upgrade retained its environment and recovery intent", "error", errorChainText(err))
		}
		runtime.removeCompletedLifecycle(result)
	})
	_, err = operation.confirmAcceptance(ctx)
	return err
}
