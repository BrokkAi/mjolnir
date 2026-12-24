package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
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

func (s *ec2ReplacementService) runEc2ReplacementPreprovisionPhase(ctx context.Context, row core.Ec2HostReplacementRecord, d ec2ProvisionDeps) (core.Ec2HostReplacementRecord, bool, error) {
	confirmed := ec2PreprovisionFenced(row)
	parked := row.CurrentAttemptDisposition != nil && (*row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred || *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionPreprovisionPaused)
	if !confirmed && !parked && row.CompletedNewOperation == nil && (row.CurrentAttemptOperation != nil || row.CurrentAttemptIndex < len(row.Placements)) {
		old, matches, err := ec2ProvisionCheckOld(d, row)
		if err != nil {
			return row, false, err
		}
		confirmed = old.InstanceTerminated && old.ReplacementTombstone
		if matches && !confirmed {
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
				s.state.markEc2OperationDead(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
				s.stopImdsWatcherForOperation(row.TargetName, row.OldOperation)
			}
			if decision == core.Ec2PreprovisionWait {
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
				if (!observed.Load() && !ec2PreprovisionFenced(next)) || ctx.Err() != nil || core.UpgradeIsDraining() {
					return next, cont, err
				}
				if err != nil {
					s.logError(ctx, row.TargetName, err)
				}
				if next.ReplacementID != row.ReplacementID {
					return next, cont, err
				}
				if next.PausedBeforeFencing() {
					updated, handled, recErr := s.recheckPausedStandby(ctx, next)
					if recErr != nil {
						return next, false, recErr
					}
					return updated, handled && updated.Phase == core.Ec2ReplacementPhaseFencing, nil
				}
				if next.Phase != row.Phase {
					if next.Phase == core.Ec2ReplacementPhasePreprovisionAborted {
						// Confirmation arrived after PreprovisionAborted committed and
						// monitorSpotLoss already stopped the IMDS watcher.
						s.wakes.wake(row.TargetName, true)
					}
					return next, cont, err
				}
				row = next
				confirmed = true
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
		switch core.Ec2PreprovisionConfirmDecision(ec2PreprovisionStatus(verdict), now.Sub(started) >= s.cfg.preprovisionNoticeTimeout) {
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
	return d.commitPreprovisionLocked(ctx, s.state, cloud, row, phase, msg, !matches, confirmed)
}

// Both early cancellation during placement and a later false notice must
// leave cleanup recoverable until the replacement row drops the attempt.
func (d ec2ProvisionDeps) commitPreprovisionLocked(ctx context.Context, r *RuntimeState, cloud *controller.Ec2Cloud, row core.Ec2HostReplacementRecord, phase core.Ec2HostReplacementPhase, msg string, configChanged, confirmed bool) (core.Ec2HostReplacementRecord, bool, error) {
	var cleanedDir string
	var err error
	if op := ec2ReplacementAttempt(row); op != nil && phase != core.Ec2ReplacementPhaseFencing {
		cleanedDir, err = d.cleanPreprovisionLocked(ctx, cloud, row, *op)
		if err != nil {
			if ec2ClaimEIPCancelled(ctx, err) {
				return row, false, err
			}
			phase = core.Ec2ReplacementPhasePaused
			detail := l10n.F("Replacement cleanup failed (%s). Check the replacement and run mj ec2 destroy %s --region %s", err.Error(), *op, row.Region)
			if msg != "" {
				msg += " " + detail
			} else {
				msg = detail
			}
		}
	}
	if ctx.Err() != nil {
		return row, false, ctx.Err()
	}
	confirmedAbort := false
	next, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		hasConfirmed := confirmed || len(next.SessionsToResume) > 0 || d.confirmedDuringProvision != nil && d.confirmedDuringProvision.Load()
		targetPhase := phase
		if configChanged && hasConfirmed && targetPhase == core.Ec2ReplacementPhasePreprovisionAborted {
			targetPhase = core.Ec2ReplacementPhaseCancelled
		}
		confirmedAbort = !configChanged && (targetPhase == core.Ec2ReplacementPhasePreprovisionAborted || targetPhase == core.Ec2ReplacementPhaseCancelled) && hasConfirmed
		if !confirmedAbort {
			next.Phase = targetPhase
		}
		next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
		if confirmedAbort {
			next.CompletedNewOperation = nil
			next.CurrentAttemptOperation = nil
			next.CurrentAttemptDisposition = nil
			next.LastError = nil
		} else if targetPhase == core.Ec2ReplacementPhasePaused {
			if configChanged && hasConfirmed {
				next.PauseAfterFencing()
			} else {
				disp := core.Ec2AttemptDispositionPreprovisionPaused
				next.CurrentAttemptDisposition = &disp
			}
			next.LastError = &msg
		} else if targetPhase == core.Ec2ReplacementPhasePreprovisionAborted || targetPhase == core.Ec2ReplacementPhaseCancelled {
			next.CompletedNewOperation = nil
			next.CurrentAttemptOperation = nil
			next.CurrentAttemptDisposition = nil
			next.LastError = nil
		} else if next.CurrentAttemptDisposition == nil || *next.CurrentAttemptDisposition != core.Ec2AttemptDispositionPreprovisionPaused {
			next.LastError = nil
		}
		if targetPhase == core.Ec2ReplacementPhaseFencing && ec2ReplacementAttempt(row) == nil {
			next.CurrentAttemptIndex = 0
		}
		return nil
	})
	if changed && cleanedDir != "" {
		if err := os.RemoveAll(cleanedDir); err != nil {
			slog.Warn("EC2 standby tombstone removal failed, startup will retry", "path", cleanedDir, "error", err)
		}
	}
	if changed && r != nil && next.Phase.IsTerminal() {
		for _, c := range next.SessionsToResume {
			r.wakeMailboxChildParent(c.SessionID)
		}
	}
	if changed && !confirmedAbort && msg != "" && d.notify != nil {
		d.notify(msg)
	}
	return next, changed && next.Phase == core.Ec2ReplacementPhaseFencing, err
}

// Keep the cleaned record until the replacement CAS drops its reference.
// On restart a cleaned tombstone is proof that AWS cleanup succeeded.
func (d ec2ProvisionDeps) cleanPreprovisionLocked(ctx context.Context, cloud *controller.Ec2Cloud, row core.Ec2HostReplacementRecord, op string) (string, error) {
	attempt, found, err := controller.LoadEc2Record(d.recordsRoot, op)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("missing EC2 attempt")
	}
	dir, err := attempt.Directory(d.recordsRoot)
	if err != nil {
		return "", err
	}
	if attempt.State == controller.Ec2RecordStateCleanedUp {
		return dir, nil
	}
	if attempt.LaunchUncertain || attempt.EipAllocationPending {
		return "", errors.New("uncertain EC2 attempt")
	}
	account, err := cloud.Account(ctx)
	if err != nil {
		return "", err
	}
	if account != row.Account {
		return "", fmt.Errorf("AWS account %s differs from recorded account %s", account, row.Account)
	}
	if d.cleanupLocked == nil {
		d.cleanupLocked = controller.Ec2CleanupReplacedRecordLocked
	}
	if err := d.cleanupLocked(ctx, d.recordsRoot, d.configPath, cloud, attempt, true); err != nil {
		return "", err
	}
	return dir, nil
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
	old, matches, err := ec2ProvisionCheckOld(ec2ProvisionDeps{recordsRoot: d.recordsRoot, configPath: d.configPath}, row)
	if err != nil || !matches {
		return row, false, err
	}
	if !old.InstanceTerminated || !old.ReplacementTombstone {
		verdict, err := controller.ConfirmSpotInterruption(ctx, &old, d.cloudFactory(ctx, row.Region, row.AwsProfile))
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
	}
	s.state.markEc2OperationDead(filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519"), row.TargetName, row.OldOperation, "spot interruption confirmed")
	s.stopImdsWatcherForOperation(row.TargetName, row.OldOperation)
	return store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		next.Phase = core.Ec2ReplacementPhaseFencing
		next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
		return nil
	})
}
