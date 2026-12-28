package daemon

import (
	"context"
	"path/filepath"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func recordSpotHostTerminatedLocked(record *controller.Ec2Record, root string) error {
	record.InstanceTerminated = true
	if err := controller.RecordEc2HostTermination(record); err != nil {
		return err
	}
	return record.Save(root)
}

type ec2FencingDeps struct {
	recordsRoot string
	nowFunc     func() time.Time
	notify      func(string)
}

func runEc2ReplacementFencingPhase(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, deps ec2FencingDeps) (core.Ec2HostReplacementRecord, bool, error) {
	lockCtx, cancel := ec2DrainContext(ctx)
	defer cancel()
	lock, err := controller.Ec2LockTargetContext(lockCtx, deps.recordsRoot, row.TargetName)
	if err != nil {
		if lockCtx.Err() != nil {
			return row, false, nil
		}
		return row, false, err
	}
	terminated, err := store.IsEc2OperationTerminated(row.OldOperation)
	if err == nil && !terminated {
		var record *controller.Ec2Record
		var found bool
		record, found, err = controller.LoadEc2Record(deps.recordsRoot, row.OldOperation)
		if err == nil && found {
			err = recordSpotHostTerminatedLocked(record, deps.recordsRoot)
		}
	}
	lock.Drop()
	if err != nil {
		return row, false, err
	}
	identity := filepath.Join(deps.recordsRoot, row.OldOperation, "id_ed25519")
	r.markEc2OperationDeadReplacing(identity, row.TargetName, row.OldOperation, "spot interruption confirmed")
	if _, err := r.fenceConfirmedDeadEc2Host(ctx, row, identity); err != nil {
		return row, false, err
	}
	now := time.Now
	if deps.nowFunc != nil {
		now = deps.nowFunc
	}
	exceeded, timestamps := core.Ec2SpendCapDecision(row.ReapTimestamps, now().UTC().Format(time.RFC3339Nano))
	message := l10n.F("EC2 replacement for %s paused: limit of 2 replacements per hour reached; run mj ec2 destroy %s to clean up the old host", row.TargetName, row.TargetName)
	if op := ec2ReplacementAttempt(row); op != nil {
		message += l10n.F(". Clean up the replacement with mj ec2 destroy %s --region %s", *op, row.Region)
	}
	updated, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseFencing, func(current *core.Ec2HostReplacementRecord) error {
		current.ReapTimestamps = timestamps
		if exceeded {
			current.PauseAfterFencing()
			current.LastError = &message
		} else {
			current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
		}
		current.UpdatedAt = now().UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil || !changed {
		return updated, false, err
	}
	if exceeded {
		r.settleTerminalEc2ReplacementAdmission(deps.recordsRoot, updated)
		for _, candidate := range updated.SessionsToResume {
			r.wakeMailboxChildParent(candidate.SessionID)
		}
		if deps.notify != nil {
			deps.notify(message)
		}
		return updated, false, nil
	}
	return updated, true, nil
}
