package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2SwapCleanDeps struct {
	recordsRoot, configPath string
	cloudFactory            func(context.Context, core.Ec2HostReplacementRecord) *controller.Ec2Cloud
	executorFactory         func(context.Context) core.CommandExecutor
	prestageFunc            func(context.Context, core.Ec2HostReplacementRecord)
	nowFunc                 func() time.Time
	notify                  func(string)
}

func (d ec2SwapCleanDeps) now() string {
	if d.nowFunc != nil {
		return d.nowFunc().UTC().Format(time.RFC3339Nano)
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}
func (d ec2SwapCleanDeps) notice(s string) {
	if d.notify != nil {
		d.notify(s)
	}
}
func ec2DrainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancel(ctx)
	go func() {
		if core.UpgradeGate().WaitUntilDraining(c) == nil {
			cancel()
		}
	}()
	return c, cancel
}
func ec2SwapCleanCAS(row core.Ec2HostReplacementRecord, phase core.Ec2HostReplacementPhase, msg *string, d ec2SwapCleanDeps) (core.Ec2HostReplacementRecord, bool, error) {
	return store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(v *core.Ec2HostReplacementRecord) error {
		v.Phase = phase
		v.LastError = msg
		v.UpdatedAt = d.now()
		return nil
	})
}
func ec2WakeCandidates(r *RuntimeState, row core.Ec2HostReplacementRecord) {
	for _, c := range row.SessionsToResume {
		r.wakeMailboxChildParent(c.SessionID)
	}
}
func ec2SwapPause(r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2SwapCleanDeps) (core.Ec2HostReplacementRecord, bool, error) {
	op := "unknown"
	if row.CompletedNewOperation != nil {
		op = *row.CompletedNewOperation
	}
	msg := l10n.F("Replacement operation %s in account %s, region %s requires manual cleanup: mj ec2 destroy %s --region %s", op, row.Account, row.Region, op, row.Region)
	updated, changed, err := ec2SwapCleanCAS(row, core.Ec2ReplacementPhasePaused, &msg, d)
	if changed {
		ec2WakeCandidates(r, row)
		d.notice(msg)
	}
	return updated, false, err
}

func runEc2ReplacementSwapPhase(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2SwapCleanDeps) (core.Ec2HostReplacementRecord, bool, error) {
	if row.CompletedNewOperation == nil {
		return ec2SwapPause(r, row, d)
	}
	lockCtx, cancel := ec2DrainContext(ctx)
	defer cancel()
	lock, err := controller.Ec2LockTargetContext(lockCtx, d.recordsRoot, row.TargetName)
	if err != nil {
		if lockCtx.Err() != nil {
			return row, false, nil
		}
		return row, false, err
	}
	defer lock.Drop()
	cfg, err := core.ConfigLoadFrom(d.configPath)
	if err != nil {
		return row, false, err
	}
	oldKey := filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519")
	newKey := filepath.Join(d.recordsRoot, *row.CompletedNewOperation, "id_ed25519")
	machine, machineOK := cfg.Machines[core.MachineID(row.TargetName)].(core.MachineSsh)
	target, targetOK := cfg.Targets[row.TargetName].(core.TargetTemplateSshPodman)
	_, disabled := cfg.DisabledTargets[row.TargetName]
	var resolved core.MachineID
	var resolvedOK bool
	if targetOK {
		resolved, resolvedOK = core.TargetMachineID(target, cfg.Machines)
	}
	targetOK = targetOK && !disabled && resolvedOK && resolved == core.MachineID(row.TargetName)
	match := func(p *string, key string) bool { return p != nil && core.HostPathEqual(*p, key) }
	input := core.Ec2SwapInput{MachineMatchesOld: machineOK && match(machine.SSH.IdentityFile, oldKey), MachineMatchesNew: machineOK && match(machine.SSH.IdentityFile, newKey), TargetMatchesOld: targetOK && match(target.SSH.IdentityFile, oldKey), TargetMatchesNew: targetOK && match(target.SSH.IdentityFile, newKey)}
	newRecord, found, err := controller.LoadEc2Record(d.recordsRoot, *row.CompletedNewOperation)
	if err != nil {
		return row, false, err
	}
	input.NewRecordMissingOrDestroyed = !found || newRecord.DestroyRequested || newRecord.InstanceTerminated || newRecord.State == controller.Ec2RecordStateCleanedUp
	if found {
		input.HostReady = newRecord.HostReady
	}
	if input.MachineMatchesOld && input.TargetMatchesOld {
		old, exists, e := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
		if e != nil {
			return row, false, e
		}
		input.OldDestroyRequested = !exists || old.DestroyRequested
	}
	switch core.Ec2SwapDecision(input) {
	case core.Ec2SwapEffectCancelNewAttemptDestroyed:
		updated, changed, e := ec2SwapCleanCAS(row, core.Ec2ReplacementPhaseCancelled, nil, d)
		if changed {
			ec2WakeCandidates(r, row)
		}
		return updated, false, e
	case core.Ec2SwapEffectPauseForManualCleanup:
		return ec2SwapPause(r, row, d)
	case core.Ec2SwapEffectProceed:
		e := controller.Ec2SwapTargetConfigLockedWithAdmission(lockCtx, d.recordsRoot, d.configPath, row.TargetName, oldKey, newRecord, func() (func(), error) {
			work, err := core.UpgradeActivityUnlessDraining("ec2 spot target swap")
			if err != nil {
				return nil, err
			}
			return work.Release, nil
		})
		if isUpgradeHandoffRefusal(e) || lockCtx.Err() != nil {
			return row, false, nil
		}
		if errors.Is(e, controller.ErrEc2SwapTargetChanged) {
			return ec2SwapPause(r, row, d)
		}
		if e != nil {
			return row, false, e
		}
	case core.Ec2SwapEffectAlreadySwappedRollForward:
	}
	if err := lock.Release(); err != nil {
		return row, false, err
	}
	if err := r.ReloadController(ctx); err != nil {
		return row, false, err
	}
	// A lifecycle that held the group during the first fence may have
	// finished while the replacement was being provisioned.
	fenceSummary, err := r.fenceConfirmedDeadEc2Host(ctx, row, oldKey)
	if err != nil {
		return row, false, err
	}
	r.clearEc2OperationDeadAfterReload(oldKey)
	if d.prestageFunc != nil {
		d.prestageFunc(ctx, row)
	}
	updated, changed, err := ec2SwapCleanCAS(row, core.Ec2ReplacementPhaseResumingSessions, nil, d)
	// A lifecycle may have yielded to swapping_target after the last
	// fence and released its group before the phase change.
	if changed && len(fenceSummary.SkippedSessions) > 0 {
		if _, retireErr := r.retireTerminatedEc2HostGroups(ctx, oldKey, "", nil); retireErr != nil {
			slog.Warn("could not retire skipped EC2 environments after target swap", "target", row.TargetName, "error", retireErr)
		}
	}
	return updated, changed, err
}

func runEc2ReplacementCleanOldHostPhase(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2SwapCleanDeps) (core.Ec2HostReplacementRecord, error) {
	lockCtx, cancel := ec2DrainContext(ctx)
	defer cancel()
	lock, err := controller.Ec2LockTargetContext(lockCtx, d.recordsRoot, row.TargetName)
	if err != nil {
		if lockCtx.Err() != nil {
			return row, nil
		}
		return row, err
	}
	defer lock.Drop()
	old, exists, err := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
	if err != nil {
		return row, err
	}
	identity := filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519")
	input := core.Ec2CleanupInput{OldRecordExists: exists}
	if exists {
		input.AlreadyCleaned = old.State == controller.Ec2RecordStateCleanedUp
		input.ActionableReferences, err = store.HasActionableReferencesToEc2Identity(identity)
		if err != nil {
			return row, err
		}
		input.PreSwapAdmissions = r.hasPreSwapAdmissionsForEc2Identity(identity)
	}
	decision := core.Ec2CleanupAndTombstoneDecision(input)
	if decision == core.Ec2CleanupContinue {
		var cloud *controller.Ec2Cloud
		if d.cloudFactory != nil {
			cloud = d.cloudFactory(lockCtx, row)
		} else {
			var executor core.CommandExecutor = core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(lockCtx)
			if d.executorFactory != nil {
				executor = d.executorFactory(lockCtx)
			}
			cloud = controller.NewEc2Cloud(&row.Region, row.AwsProfile, executor)
		}
		var account string
		account, err = cloud.Account(lockCtx)
		if err == nil && account != row.Account {
			err = fmt.Errorf("AWS account %s differs from recorded account %s", account, row.Account)
		}
		if err == nil {
			err = controller.Ec2CleanupReplacedRecordLocked(lockCtx, d.recordsRoot, d.configPath, cloud, old, input.ActionableReferences || input.PreSwapAdmissions)
		}
		input.Err = err
		input.AWSComplete = err == nil
		decision = core.Ec2CleanupAndTombstoneDecision(input)
	}
	if decision == core.Ec2CleanupResumeLater || lockCtx.Err() != nil {
		return row, nil
	}
	if decision == core.Ec2CleanupCompleteWithWarning {
		warning := l10n.F("Cleanup of old EC2 operation %s failed: %v; retry with mj ec2 destroy %s --region %s", row.OldOperation, err, row.OldOperation, row.Region)
		slog.Warn("EC2 replacement old host cleanup failed", "target_id", row.TargetName, "error", err)
		if e := lock.Release(); e != nil {
			return row, e
		}
		updated, changed, e := ec2SwapCleanCAS(row, core.Ec2ReplacementPhaseCompleted, &warning, d)
		if changed {
			d.notice(warning)
		}
		return updated, e
	}
	if decision == core.Ec2CleanupCompleteRemove && exists {
		dir, e := old.Directory(d.recordsRoot)
		if e != nil {
			return row, e
		}
		if e = os.RemoveAll(dir); e != nil {
			return row, e
		}
	}
	if err := lock.Release(); err != nil {
		return row, err
	}
	updated, changed, err := ec2SwapCleanCAS(row, core.Ec2ReplacementPhaseCompleted, nil, d)
	if changed {
		resumed := 0
		for _, v := range row.ResumedSessions {
			if v == "resumed" {
				resumed++
			}
		}
		newID := ""
		if row.CompletedNewOperation != nil {
			rec, found, _ := controller.LoadEc2Record(d.recordsRoot, *row.CompletedNewOperation)
			if found && rec.InstanceID != nil {
				newID = *rec.InstanceID
			}
		}
		d.notice(l10n.F("Replaced Spot host %s (%s -> %s) and resumed %d of %d sessions.", row.TargetName, row.OldInstanceID, newID, resumed, len(row.SessionsToResume)))
	}
	if err == nil {
		if sweepErr := sweepUnreferencedEc2ReplacementTombstones(r, d.recordsRoot); sweepErr != nil {
			slog.Warn("EC2 replacement tombstone sweep failed", "target_id", row.TargetName, "error", sweepErr)
		}
	}
	return updated, err
}

func sweepUnreferencedEc2ReplacementTombstones(r *RuntimeState, recordsRoot string) error {
	records, failures, err := controller.Ec2RecordsTolerant(recordsRoot)
	if err != nil {
		return err
	}
	for _, failure := range failures {
		slog.Warn("could not scan EC2 record", "operation", failure.Operation, "path", failure.Path, "error", failure.Err)
	}
	var errs []error
	for _, rec := range records {
		if rec.State != controller.Ec2RecordStateCleanedUp || !rec.ReplacementTombstone {
			continue
		}
		err := func() error {
			if err := os.MkdirAll(filepath.Join(recordsRoot, "locks"), 0o777); err != nil {
				return err
			}
			if err := core.ValidateID("EC2 target", rec.Target); err != nil {
				return err
			}
			lock, ok, err := core.TryAcquireFileLock(filepath.Join(recordsRoot, "locks", rec.Target+".lock"))
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			defer lock.Drop()
			current, found, err := controller.LoadEc2Record(recordsRoot, rec.Operation)
			if err != nil || !found {
				return err
			}
			if current.State != controller.Ec2RecordStateCleanedUp || !current.ReplacementTombstone {
				return nil
			}
			// The replacement writer drops this reference only after AWS
			// cleanup succeeds. A handoff can leave the tombstone as its receipt.
			row, err := store.LoadEc2HostReplacement(current.Target)
			if err != nil {
				return err
			}
			if row != nil && row.Phase.IsInFlight() {
				if op := ec2ReplacementAttempt(*row); op != nil && *op == current.Operation {
					return nil
				}
			}
			dir, err := current.Directory(recordsRoot)
			if err != nil {
				return err
			}
			identity := filepath.Join(dir, "id_ed25519")
			refs, err := store.HasActionableReferencesToEc2Identity(identity)
			if err != nil {
				return err
			}
			if refs || r.hasPreSwapAdmissionsForEc2Identity(identity) {
				return nil
			}
			return os.RemoveAll(dir)
		}()
		if err != nil {
			errs = append(errs, fmt.Errorf("EC2 tombstone operation %s target %s: %w", rec.Operation, rec.Target, err))
		}
	}
	return errors.Join(errs...)
}
