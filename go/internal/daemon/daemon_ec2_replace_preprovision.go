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
		if err != nil {
			s.logError(ctx, row.TargetName, err)
			continue
		}
		if _, ok := verdict.(controller.ConfirmedSpot); !ok {
			continue
		}
		confirmed.Store(true)
		key := filepath.Join(s.cfg.recordsRoot, row.OldOperation, "id_ed25519")
		s.state.markEc2OperationDead(key, row.TargetName, row.OldOperation, "spot interruption confirmed")
		s.stopImdsWatcherForOperation(row.TargetName, row.OldOperation)
		_, err = s.state.fenceConfirmedDeadEc2Host(ctx, row, key)
		s.logError(ctx, row.TargetName, err)
		return
	}
}

func (s *ec2ReplacementService) runEc2ReplacementPreprovisionPhase(ctx context.Context, row core.Ec2HostReplacementRecord, d ec2ProvisionDeps) (core.Ec2HostReplacementRecord, bool, error) {
	confirmed := ec2PreprovisionFenced(row)
	parked := row.CurrentAttemptDisposition != nil && (*row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred || *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionPreprovisionPaused)
	if !confirmed && !parked && row.CompletedNewOperation == nil && (row.CurrentAttemptOperation != nil || row.CurrentAttemptIndex < len(row.Placements)) {
		old, matches, err := ec2ProvisionCheckOld(d, row)
		if err != nil {
			return row, false, err
		}
		if !matches {
			return runEc2ReplacementProvisionPhase(ctx, s.state, row, d)
		}
		confirmed = old.InstanceTerminated && old.ReplacementTombstone
		if !confirmed {
			signals, unsubscribe := s.wakes.monitorWakes(row.TargetName)
			monitorCtx, stop := ec2DrainContext(ctx)
			var observed atomic.Bool
			var wg sync.WaitGroup
			wg.Go(func() { s.monitorSpotLoss(monitorCtx, row, old, signals, &observed) })
			d.confirmedDuringProvision = &observed
			next, cont, err := runEc2ReplacementProvisionPhase(ctx, s.state, row, d)
			stop()
			unsubscribe()
			wg.Wait()
			if !observed.Load() || ctx.Err() != nil || core.UpgradeIsDraining() {
				return next, cont, err
			}
			if err != nil {
				s.logError(ctx, row.TargetName, err)
			}
			if next.Phase != row.Phase || next.ReplacementID != row.ReplacementID {
				return next, cont, err
			}
			row = next
			confirmed = true
		}
	}
	ctx, cancel := ec2DrainContext(ctx)
	defer cancel()
	lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName)
	if err != nil {
		return row, false, err
	}
	defer lock.Drop()
	old, matches, err := ec2ProvisionCheckOld(d, row)
	if err != nil {
		return row, false, err
	}
	cloud := d.cloudFactory(ctx, row)
	now := d.nowFunc().UTC()
	phase := core.Ec2ReplacementPhasePreprovisionAborted
	msg := l10n.F("Stopped preparing a replacement for %s because its configuration changed.", row.TargetName)
	if matches {
		var verdict controller.SpotInterruptionVerdict = controller.ConfirmedSpot{}
		if !confirmed && (!old.InstanceTerminated || !old.ReplacementTombstone) {
			verdict, err = controller.ConfirmSpotInterruption(ctx, &old, cloud)
			if err != nil {
				return row, false, err
			}
		}
		started, err := time.Parse(time.RFC3339Nano, row.StartedAt)
		if err != nil {
			return row, false, err
		}
		var status core.Ec2PreprovisionStatus
		switch verdict.(type) {
		case controller.ConfirmedSpot:
			status = core.Ec2PreprovisionConfirmed
		case controller.ShuttingDown:
			status = core.Ec2PreprovisionShuttingDown
		case controller.NotTerminated:
			status = core.Ec2PreprovisionLive
		case controller.AuthFailed, controller.UserOrOtherTermination:
			status = core.Ec2PreprovisionRejected
		}
		switch core.Ec2PreprovisionConfirmDecision(status, now.Sub(started) >= s.cfg.preprovisionNoticeTimeout) {
		case core.Ec2PreprovisionWait:
			return row, false, nil
		case core.Ec2PreprovisionFence:
			if !old.InstanceTerminated || !old.ReplacementTombstone {
				old.InstanceTerminated = true
				old.ReplacementTombstone = true
				if err := old.Save(d.recordsRoot); err != nil {
					return row, false, err
				}
			}
			s.state.markEc2OperationDead(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
			phase = core.Ec2ReplacementPhaseFencing
			msg = ""
		case core.Ec2PreprovisionAbort:
			msg = l10n.F("Stopped preparing a replacement for %s because AWS did not confirm the Spot interruption.", row.TargetName)
		case core.Ec2PreprovisionCancel:
			phase = core.Ec2ReplacementPhaseCancelled
			s.claimEIPDeps().suppress(row.OldOperation)
			msg = l10n.F("Automatic replacement of %s stopped because AWS did not report a Spot termination.", row.TargetName)
			if auth, ok := verdict.(controller.AuthFailed); ok {
				msg = l10n.F("Automatic replacement of %s stopped: AWS authentication failed (%s).", row.TargetName, auth.Code)
			}
		}
	}
	if op := ec2ReplacementAttempt(row); op != nil && phase != core.Ec2ReplacementPhaseFencing {
		if err := d.cleanPreprovisionLocked(ctx, cloud, row, *op); err != nil {
			if ec2ClaimEIPCancelled(ctx, err) {
				return row, false, err
			}
			phase = core.Ec2ReplacementPhasePaused
			msg += l10n.F(" Replacement cleanup failed (%s). Check the replacement and run mj ec2 destroy %s --region %s", err.Error(), *op, row.Region)
		}
	}
	if ctx.Err() != nil {
		return row, false, ctx.Err()
	}
	next, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		next.Phase = phase
		next.UpdatedAt = now.Format(time.RFC3339Nano)
		if phase == core.Ec2ReplacementPhasePaused {
			disp := core.Ec2AttemptDispositionPreprovisionPaused
			next.CurrentAttemptDisposition = &disp
			next.LastError = &msg
		} else if next.CurrentAttemptDisposition == nil || *next.CurrentAttemptDisposition != core.Ec2AttemptDispositionPreprovisionPaused {
			next.LastError = nil
		}
		if phase == core.Ec2ReplacementPhaseFencing && ec2ReplacementAttempt(row) == nil {
			next.CurrentAttemptIndex = 0
		}
		return nil
	})
	if changed && msg != "" {
		s.emitNotice(msg)
	}
	return next, changed && phase == core.Ec2ReplacementPhaseFencing, err
}

func (d ec2ProvisionDeps) cleanPreprovisionLocked(ctx context.Context, cloud *controller.Ec2Cloud, row core.Ec2HostReplacementRecord, op string) error {
	attempt, found, err := controller.LoadEc2Record(d.recordsRoot, op)
	if err != nil {
		return err
	}
	if !found || attempt.LaunchUncertain || attempt.EipAllocationPending {
		return errors.New("uncertain EC2 attempt")
	}
	account, err := cloud.Account(ctx)
	if err != nil {
		return err
	}
	if account != row.Account {
		return fmt.Errorf("AWS account %s differs from recorded account %s", account, row.Account)
	}
	if d.cleanupLocked == nil {
		d.cleanupLocked = controller.Ec2CleanupReplacedRecordLocked
	}
	return d.cleanupLocked(ctx, d.recordsRoot, d.configPath, cloud, attempt, false)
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
	old, eligible, err := ec2ClaimEIPActive(d, row.TargetName)
	if err != nil || !eligible || old.Operation != row.OldOperation || !ec2StoppedBeforeConfirmation(row.Phase, old) {
		return row, false, err
	}
	verdict, err := controller.ConfirmSpotInterruption(ctx, old, d.cloudFactory(ctx, row.Region, row.AwsProfile))
	if err != nil {
		return row, false, err
	}
	switch verdict.(type) {
	case controller.ShuttingDown:
		s.wakes.scheduleRetry(row.TargetName, s.cfg.preprovisionConfirmPollInterval, false)
		return row, true, nil
	case controller.AuthFailed, controller.UserOrOtherTermination, controller.NotTerminated:
		return row, true, nil
	case controller.ConfirmedSpot:
	}
	old.InstanceTerminated = true
	old.ReplacementTombstone = true
	if err := old.Save(d.recordsRoot); err != nil {
		return row, false, err
	}
	s.state.markEc2OperationDead(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
	s.stopImdsWatcherForOperation(row.TargetName, row.OldOperation)
	return store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		disp := core.Ec2AttemptDispositionPreprovisionPaused
		next.CurrentAttemptDisposition = &disp
		next.Phase = core.Ec2ReplacementPhaseFencing
		next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
		return nil
	})
}
