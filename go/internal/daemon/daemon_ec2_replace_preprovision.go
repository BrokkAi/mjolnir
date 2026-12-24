package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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

// runTarget serializes the placement loop and AWS confirmation. Re-enter after
// each durable resting point so a restart follows the same path.
func (s *ec2ReplacementService) runEc2ReplacementPreprovisionPhase(ctx context.Context, row core.Ec2HostReplacementRecord, d ec2ProvisionDeps) (core.Ec2HostReplacementRecord, bool, error) {
	deferred := row.CurrentAttemptDisposition != nil && *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred
	if !deferred && row.CompletedNewOperation == nil && (row.CurrentAttemptOperation != nil || row.CurrentAttemptIndex < len(row.Placements)) {
		return runEc2ReplacementProvisionPhase(ctx, s.state, row, d)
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
		if !old.InstanceTerminated || !old.ReplacementTombstone {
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
		next.LastError = nil
		if phase == core.Ec2ReplacementPhasePaused {
			next.LastError = &msg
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
