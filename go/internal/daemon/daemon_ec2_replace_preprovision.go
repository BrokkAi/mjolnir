package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func ec2ReplacementAttempt(row core.Ec2HostReplacementRecord) *string {
	if row.CompletedNewOperation != nil {
		return row.CompletedNewOperation
	}
	return row.CurrentAttemptOperation
}

// A monitor can retire sessions while bootstrap holds the target lock.
// The target runner remains the only writer of host records and phase changes.
func (s *ec2ReplacementService) monitorSpotLoss(ctx context.Context, row core.Ec2HostReplacementRecord, old controller.Ec2Record, signals <-chan struct{}, confirmed *atomic.Bool) {
	ticker := time.NewTicker(s.cfg.preprovisionConfirmPollInterval)
	defer ticker.Stop()
	cloud := s.cfg.cloudFactory(ctx, row.Region, row.AwsProfile)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-signals:
		}
		verdict, err := controller.ConfirmSpotInterruption(ctx, &old, cloud)
		s.logProbeError(ctx, row.OldOperation, err)
		if err != nil {
			continue
		}
		if _, ok := verdict.(controller.ConfirmedSpot); !ok {
			continue
		}
		confirmed.Store(true)
		key := filepath.Join(s.cfg.recordsRoot, row.OldOperation, "id_ed25519")
		s.state.markEc2OperationDeadReplacing(key, row.TargetName, row.OldOperation, "spot interruption confirmed")
		s.stopImdsWatcher(row.OldOperation)
		_, err = s.state.fenceConfirmedDeadEc2Host(ctx, row, key)
		s.logProbeError(ctx, row.OldOperation, err)
		return
	}
}

func ec2PreprovisionStatus(verdict controller.SpotInterruptionVerdict) core.Ec2PreprovisionStatus {
	switch verdict.(type) {
	case controller.ConfirmedSpot:
		return core.Ec2PreprovisionConfirmed
	case controller.ShuttingDown:
		return core.Ec2PreprovisionShuttingDown
	case controller.NotTerminated:
		return core.Ec2PreprovisionLive
	case controller.AuthFailed:
		return core.Ec2PreprovisionAuthFailed
	default:
		return core.Ec2PreprovisionRejected
	}
}

// Manual destroy records termination too. Only an active host without
// DestroyRequested can supply durable confirmation of a Spot interruption;
// matches separately decides whether the target configuration still allows
// keeping the standby.
func ec2CheckPreprovisionHost(d ec2ProvisionDeps, row core.Ec2HostReplacementRecord) (old controller.Ec2Record, matches, terminated bool, err error) {
	old, matches, err = ec2ProvisionCheckOld(d, row)
	if err == nil && old.Operation != "" && !old.DestroyRequested && old.State == controller.Ec2RecordStateActive {
		terminated, err = store.IsEc2OperationTerminated(row.OldOperation)
	}
	return
}

func (s *ec2ReplacementService) runEc2ReplacementPreprovisionPhase(ctx context.Context, row core.Ec2HostReplacementRecord, d ec2ProvisionDeps) (core.Ec2HostReplacementRecord, bool, error) {
	confirmed := ec2PreprovisionFenced(row)
	parked := row.CurrentAttemptDisposition != nil && (*row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred || *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionPreprovisionPaused)
	if !confirmed && !parked && row.CompletedNewOperation == nil && (row.CurrentAttemptOperation != nil || row.CurrentAttemptIndex < len(row.Placements)) {
		old, matches, terminated, err := ec2CheckPreprovisionHost(d, row)
		if err != nil {
			return row, false, err
		}
		if matches && !terminated {
			// Check AWS once before launching or continuing speculative work so
			// restart recovery after a zero-mirror fence notices confirmed loss
			// immediately without starting another placement step.
			started, err := time.Parse(time.RFC3339Nano, row.StartedAt)
			if err != nil {
				return row, false, err
			}
			verdict, err := controller.ConfirmSpotInterruption(ctx, &old, d.cloudFactory(ctx, row))
			if err != nil {
				return row, false, err
			}
			decision := core.Ec2PreprovisionConfirmDecision(ec2PreprovisionStatus(verdict), d.nowFunc().UTC().Sub(started) >= s.cfg.preprovisionNoticeTimeout)
			if decision == core.Ec2PreprovisionFence {
				confirmed = true
				s.state.markEc2OperationDeadReplacing(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
				s.stopImdsWatcher(row.OldOperation)
			}
			if decision == core.Ec2PreprovisionWait {
				signals, unsubscribe := s.wakes.monitorWakes(row.OldOperation)
				monitorCtx, stop := ec2DrainContext(ctx)
				var observed atomic.Bool
				var wg sync.WaitGroup
				wg.Go(func() { s.monitorSpotLoss(monitorCtx, row, old, signals, &observed) })
				d.confirmedDuringProvision = &observed
				next, cont, provErr := runEc2ReplacementProvisionPhase(ctx, s.state, row, d)
				stop()
				unsubscribe()
				wg.Wait()
				d.confirmedDuringProvision = nil
				if ctx.Err() != nil || core.UpgradeIsDraining() {
					return next, false, provErr
				}
				reloaded, loadErr := store.LoadEc2HostReplacement(row.TargetName)
				if loadErr != nil {
					return row, false, loadErr
				}
				if reloaded != nil && reloaded.ReplacementID == row.ReplacementID {
					row = *reloaded
				} else if next.ReplacementID == row.ReplacementID {
					row = next
				}
				if row.Phase != core.Ec2ReplacementPhasePreprovisioning {
					return row, false, provErr
				}
				confirmed = observed.Load() || ec2PreprovisionFenced(row)
				if provErr != nil {
					if !confirmed {
						return row, false, provErr
					}
					s.logError(ctx, row.OldOperation, provErr)
				} else if !confirmed && !cont {
					return row, false, nil
				}
			}
		}
	}
	ctx, cancel := ec2DrainContext(ctx)
	defer cancel()
	lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName)
	if err != nil {
		return row, false, err
	}
	defer lock.Drop()
	old, matches, terminated, err := ec2CheckPreprovisionHost(d, row)
	if err != nil {
		return row, false, err
	}
	confirmed = confirmed || ec2PreprovisionFenced(row) || terminated
	standbyDestroyed := false
	if op := ec2ReplacementAttempt(row); op != nil {
		rec, exists, err := controller.LoadEc2Record(d.recordsRoot, *op)
		if err != nil {
			return row, false, err
		}
		standby := row.CurrentAttemptDisposition != nil && (*row.CurrentAttemptDisposition == core.Ec2AttemptReady || *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred)
		standbyDestroyed = !exists || rec.DestroyRequested || rec.State == controller.Ec2RecordStateCleanedUp || (rec.InstanceTerminated && !standby)
	}
	cloud := d.cloudFactory(ctx, row)
	now := d.nowFunc().UTC()
	phase := core.Ec2ReplacementPhasePreprovisionAborted
	msg := l10n.F("Stopped preparing a replacement for %s because its configuration changed.", row.TargetName)
	if !confirmed && matches {
		verdict, err := controller.ConfirmSpotInterruption(ctx, &old, cloud)
		if err != nil {
			return row, false, err
		}
		started, err := time.Parse(time.RFC3339Nano, row.StartedAt)
		if err != nil {
			return row, false, err
		}
		switch core.Ec2PreprovisionConfirmDecision(ec2PreprovisionStatus(verdict), now.Sub(started) >= s.cfg.preprovisionNoticeTimeout) {
		case core.Ec2PreprovisionWait:
			if !standbyDestroyed {
				return row, false, nil
			}
			msg = ""
		case core.Ec2PreprovisionFence:
			confirmed = true
		case core.Ec2PreprovisionAbort:
			msg = l10n.F("Stopped preparing a replacement for %s because AWS did not confirm the Spot interruption.", row.TargetName)
			if auth, ok := verdict.(controller.AuthFailed); ok {
				s.claimEIPDeps().suppress(row.OldOperation)
				msg = l10n.F("Automatic replacement of %s stopped: AWS authentication failed (%s).", row.TargetName, auth.Code)
			}
		case core.Ec2PreprovisionCancel:
			phase = core.Ec2ReplacementPhaseCancelled
			s.claimEIPDeps().suppress(row.OldOperation)
			msg = l10n.F("Automatic replacement of %s stopped because AWS did not report a Spot termination.", row.TargetName)
		}
	}
	if confirmed {
		if old.Operation != "" && !terminated {
			if err := recordSpotHostTerminatedLocked(&old, d.recordsRoot); err != nil {
				return row, false, err
			}
		}
		s.state.markEc2OperationDeadReplacing(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
		s.stopImdsWatcher(row.OldOperation)
		phase = core.Ec2ReplacementPhaseFencing
		msg = ""
	}
	dropStandby := phase != core.Ec2ReplacementPhaseFencing || !matches || standbyDestroyed
	return s.commitPreprovisionLocked(ctx, d, cloud, row, phase, msg, dropStandby)
}

// All phase exits out of pre-provisioning pass through this single locked commit
// after monitorSpotLoss has stopped, leaving standby cleanup recoverable until
// the replacement row drops the attempt.
func (s *ec2ReplacementService) commitPreprovisionLocked(ctx context.Context, d ec2ProvisionDeps, cloud *controller.Ec2Cloud, row core.Ec2HostReplacementRecord, phase core.Ec2HostReplacementPhase, msg string, dropStandby bool) (core.Ec2HostReplacementRecord, bool, error) {
	cleanupFailed := false
	if op := ec2ReplacementAttempt(row); op != nil && dropStandby {
		if err := d.cleanPreprovisionLocked(ctx, cloud, row, *op); err != nil {
			if ec2ClaimEIPCancelled(ctx, err) {
				return row, false, err
			}
			cleanupFailed = true
			detail := l10n.F("Replacement cleanup failed (%s). Check the replacement and run mj ec2 destroy %s --region %s", err.Error(), *op, row.Region)
			if msg != "" {
				msg += " " + detail
			} else {
				msg = detail
			}
			if phase != core.Ec2ReplacementPhaseFencing {
				phase = core.Ec2ReplacementPhasePaused
			}
		}
	}
	if ctx.Err() != nil {
		return row, false, ctx.Err()
	}
	next, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		next.Phase = phase
		next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
		if phase == core.Ec2ReplacementPhasePaused || cleanupFailed {
			disp := core.Ec2AttemptDispositionPreprovisionPaused
			next.CurrentAttemptDisposition = &disp
			next.LastError = &msg
		} else if dropStandby {
			next.CompletedNewOperation = nil
			next.CurrentAttemptOperation = nil
			next.CurrentAttemptDisposition = nil
			next.LastError = nil
			if phase == core.Ec2ReplacementPhaseFencing {
				next.CurrentAttemptIndex = 0
			}
		} else if next.CurrentAttemptDisposition == nil || *next.CurrentAttemptDisposition != core.Ec2AttemptDispositionPreprovisionPaused {
			next.LastError = nil
		}
		if phase == core.Ec2ReplacementPhaseFencing && ec2ReplacementAttempt(row) == nil && next.CurrentAttemptIndex >= len(next.Placements) {
			next.CurrentAttemptIndex = 0
		}
		return nil
	})
	if changed && phase != core.Ec2ReplacementPhaseFencing {
		s.state.settleTerminalEc2ReplacementAdmission(d.recordsRoot, next)
	}
	if changed && msg != "" && d.notify != nil {
		d.notify(msg)
	}
	return next, changed && next.Phase == core.Ec2ReplacementPhaseFencing, err
}

// Cleanup removes the directory before the CAS. On retry a missing
// attempt means cleanup already finished, including a manual destroy.
func (d ec2ProvisionDeps) cleanPreprovisionLocked(ctx context.Context, cloud *controller.Ec2Cloud, row core.Ec2HostReplacementRecord, op string) error {
	attempt, found, err := controller.LoadEc2Record(d.recordsRoot, op)
	if err != nil || !found {
		return err
	}
	if attempt.State == controller.Ec2RecordStateCleanedUp {
		return controller.Ec2RemoveInactiveRecordLocked(d.recordsRoot, attempt)
	}
	if attempt.LaunchUncertain || attempt.EipAllocationPending {
		return errors.New("uncertain EC2 attempt")
	}
	account, err := cloud.Account(ctx)
	if err != nil {
		return err
	}
	if account != row.Account {
		return fmt.Errorf("AWS account %s differs from recorded account %s", account, row.Account)
	}
	return d.cleanupAttempt(ctx, cloud, attempt)
}

// A failed standby cleanup needs operator attention but does not settle the
// fate of the original instance. Keep its pause reason through fencing.
func (s *ec2ReplacementService) recheckPausedStandby(ctx context.Context, row core.Ec2HostReplacementRecord) (core.Ec2HostReplacementRecord, bool, error) {
	ctx, cancel := ec2DrainContext(ctx)
	defer cancel()
	d := s.claimEIPDeps()
	lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName)
	if err != nil {
		return row, false, err
	}
	defer lock.Drop()
	old, matches, terminated, err := ec2CheckPreprovisionHost(ec2ProvisionDeps{recordsRoot: d.recordsRoot, configPath: d.configPath}, row)
	if err != nil || (!matches && !terminated) {
		return row, false, err
	}
	if !terminated {
		verdict, err := controller.ConfirmSpotInterruption(ctx, &old, d.cloudFactory(ctx, row.Region, row.AwsProfile))
		if err != nil {
			return row, false, err
		}
		switch verdict.(type) {
		case controller.ShuttingDown:
			s.wakes.scheduleRetry(row.OldOperation, s.cfg.preprovisionConfirmPollInterval, false)
			return row, true, nil
		case controller.AuthFailed, controller.UserOrOtherTermination, controller.NotTerminated:
			return row, true, nil
		case controller.ConfirmedSpot:
		}
		if err := recordSpotHostTerminatedLocked(&old, d.recordsRoot); err != nil {
			return row, false, err
		}
	}
	s.state.markEc2OperationDeadReplacing(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
	s.stopImdsWatcher(row.OldOperation)
	return store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		next.Phase = core.Ec2ReplacementPhaseFencing
		next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
		return nil
	})
}
