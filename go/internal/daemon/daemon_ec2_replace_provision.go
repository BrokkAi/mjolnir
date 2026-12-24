package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2ProvisionDeps struct {
	confirmedDuringProvision *atomic.Bool
	recordsRoot              string
	configPath               string
	cloudFactory             func(context.Context, core.Ec2HostReplacementRecord) *controller.Ec2Cloud
	executorFactory          func(context.Context) core.CommandExecutor
	provisionLocked          func(context.Context, string, *controller.Ec2Cloud, core.CommandExecutor, controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error)
	cleanupLocked            func(context.Context, string, string, *controller.Ec2Cloud, *controller.Ec2Record, bool) error
	newID                    func() (string, error)
	nowFunc                  func() time.Time
	notify                   func(string)
}

func ec2ProvisionCheckOld(d ec2ProvisionDeps, row core.Ec2HostReplacementRecord) (controller.Ec2Record, bool, error) {
	cfg, err := core.ConfigLoadFrom(d.configPath)
	if err != nil {
		return controller.Ec2Record{}, false, err
	}
	old, found, err := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
	if err != nil {
		return controller.Ec2Record{}, false, err
	}
	key := filepath.Join(d.recordsRoot, row.OldOperation, "id_ed25519")
	if !found {
		return controller.Ec2Record{}, false, nil
	}
	return *old, ec2ClaimEIPConfig(cfg, row.TargetName, key) && old.AutoReplace && !old.DestroyRequested && old.State == controller.Ec2RecordStateActive && old.LaunchSpec != nil, nil
}

func ec2ProvisionRemoveInert(root string, rec *controller.Ec2Record) (bool, error) {
	if rec.State != controller.Ec2RecordStatePreparing || rec.InstanceID != nil || rec.SpotRequestID != nil || rec.LaunchUncertain || rec.LaunchAcknowledged || rec.EipAllocationPending || rec.EipAllocationID != nil || rec.PublicIP != nil || rec.Platform != nil || rec.LocalNVMe || len(rec.Attempts) != 0 || rec.HostReady || rec.InstanceTerminated || rec.InstanceMissing || rec.SpotRequestResolved || rec.ReplacementTombstone {
		return false, nil
	}
	dir, err := rec.Directory(root)
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(entries) != 1 || entries[0].Name() != "resources.json" || !entries[0].Type().IsRegular() {
		return false, nil
	}
	if err := os.Remove(filepath.Join(dir, "resources.json")); err != nil {
		return false, err
	}
	return true, os.Remove(dir)
}

func runEc2ReplacementProvisionPhase(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2ProvisionDeps) (core.Ec2HostReplacementRecord, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		if core.UpgradeGate().WaitUntilDraining(ctx) == nil {
			cancel()
		}
	}()
	if d.executorFactory == nil {
		d.executorFactory = func(ctx context.Context) core.CommandExecutor {
			return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		}
	}
	if d.cloudFactory == nil {
		d.cloudFactory = func(ctx context.Context, row core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&row.Region, row.AwsProfile, d.executorFactory(ctx))
		}
	}
	if d.provisionLocked == nil {
		d.provisionLocked = controller.Ec2ProvisionPlacementLocked
	}
	if d.cleanupLocked == nil {
		d.cleanupLocked = controller.Ec2CleanupReplacedRecordLocked
	}
	if d.nowFunc == nil {
		d.nowFunc = time.Now
	}
	if d.newID == nil {
		d.newID = func() (string, error) {
			b := make([]byte, 16)
			_, err := rand.Read(b)
			return hex.EncodeToString(b), err
		}
	}
	pre := row.Phase == core.Ec2ReplacementPhasePreprovisioning
	wakeCandidates := func(candidates []core.Ec2ResumeCandidate, msg string) {
		if r != nil {
			for _, c := range candidates {
				r.wakeMailboxChildParent(c.SessionID)
			}
		}
		if msg != "" && d.notify != nil {
			d.notify(msg)
		}
	}
	wake := func(msg string) {
		wakeCandidates(row.SessionsToResume, msg)
	}
	cancelled := func(err error) bool {
		return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled)
	}
	cas := func(fn func(*core.Ec2HostReplacementRecord)) (core.Ec2HostReplacementRecord, bool, error) {
		if ctx.Err() != nil {
			wake("")
			return row, false, nil
		}
		return store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
			fn(next)
			next.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
			return nil
		})
	}
	finish := func(phase core.Ec2HostReplacementPhase, msg string) (core.Ec2HostReplacementRecord, bool, error) {
		park := pre && phase == core.Ec2ReplacementPhasePaused
		updated, changed, err := cas(func(next *core.Ec2HostReplacementRecord) {
			if park {
				disp := core.Ec2AttemptDispositionPreprovisionPaused
				next.CurrentAttemptDisposition = &disp
			} else if phase == core.Ec2ReplacementPhasePaused {
				next.PauseAfterFencing()
			} else {
				next.Phase = phase
			}
			if msg != "" {
				next.LastError = &msg
			}
		})
		if changed {
			wakeCandidates(updated.SessionsToResume, msg)
		}
		return updated, changed && park, err
	}
	pause := func(op string) (core.Ec2HostReplacementRecord, bool, error) {
		msg := l10n.F("EC2 replacement attempt %s in account %s, region %s needs attention. Run mj ec2 destroy %s --region %s", op, row.Account, row.Region, op, row.Region)
		return finish(core.Ec2ReplacementPhasePaused, msg)
	}
	ready := func(op string) (core.Ec2HostReplacementRecord, bool, error) {
		return cas(func(next *core.Ec2HostReplacementRecord) {
			disp := core.Ec2AttemptReady
			next.CompletedNewOperation = &op
			next.CurrentAttemptDisposition = &disp
			next.LastError = nil
			if !pre {
				next.Phase = core.Ec2ReplacementPhaseSwappingTarget
			}
		})
	}
	account := func(cloud *controller.Ec2Cloud) error {
		got, err := cloud.Account(ctx)
		if err != nil {
			return err
		}
		if got != row.Account {
			return errors.New("AWS account mismatch")
		}
		return nil
	}
	decisionInput := func() core.Ec2ProvisionStepInput {
		return core.Ec2ProvisionStepInput{Preprovisioning: pre, ReplacementID: row.ReplacementID, CurrentAttemptIndex: row.CurrentAttemptIndex, PlacementCount: len(row.Placements), CurrentAttemptOperation: row.CurrentAttemptOperation, Disposition: row.CurrentAttemptDisposition}
	}
	if row.CurrentAttemptDisposition != nil && *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionPreprovisionPaused {
		if core.Ec2ProvisionStepDecision(decisionInput()).Effect == core.Ec2ProvisionWait {
			return row, true, nil
		}
		return finish(core.Ec2ReplacementPhasePaused, "")
	}
	for {
		if cancelled(nil) {
			wake("")
			return row, false, nil
		}
		lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName)
		if err != nil {
			if cancelled(err) {
				wake("")
				return row, false, nil
			}
			return row, false, err
		}
		if row.CompletedNewOperation != nil && (row.CurrentAttemptOperation == nil || *row.CurrentAttemptOperation != *row.CompletedNewOperation) {
			lock.Drop()
			return pause(*row.CompletedNewOperation)
		}
		if row.CurrentAttemptOperation == nil {
			if pre && d.confirmedDuringProvision != nil && d.confirmedDuringProvision.Load() {
				lock.Drop()
				return row, true, nil
			}
			old, matches, e := ec2ProvisionCheckOld(d, row)
			if e != nil {
				lock.Drop()
				if cancelled(e) {
					wake("")
					return row, false, nil
				}
				return row, false, e
			}
			if !matches {
				lock.Drop()
				if pre {
					return row, true, nil
				}
				return finish(core.Ec2ReplacementPhaseCancelled, "")
			}
			step := core.Ec2ProvisionStepDecision(decisionInput())
			if step.Effect == core.Ec2ProvisionWait {
				lock.Drop()
				return row, true, nil
			}
			if step.Effect == core.Ec2ProvisionPause {
				lock.Drop()
				return finish(core.Ec2ReplacementPhasePaused, l10n.F("EC2 replacement for %s in account %s, region %s has an invalid placement index", row.TargetName, row.Account, row.Region))
			}
			if step.Effect == core.Ec2ProvisionFail {
				lock.Drop()
				msg := l10n.F("Spot capacity exhausted for %s in region %s", row.TargetName, row.Region)
				if row.LastError != nil && *row.LastError != "" {
					msg = *row.LastError
				}
				return finish(core.Ec2ReplacementPhaseFailed, msg)
			}
			job := row.ReplacementID + ":" + strconv.Itoa(row.CurrentAttemptIndex)
			e = controller.Ec2SweepUnlinkedInertAttemptsLocked(d.recordsRoot, row.TargetName, job, nil)
			if e != nil {
				lock.Drop()
				return row, false, e
			}
			records, failures, e := controller.Ec2RecordsTolerant(d.recordsRoot)
			if e != nil {
				lock.Drop()
				return row, false, e
			}
			for _, failure := range failures {
				slog.Warn("could not scan EC2 record", "operation", failure.Operation, "path", failure.Path, "error", failure.Err)
			}
			for _, rec := range records {
				if rec.Target == row.TargetName && rec.ReplacementJobID != nil && *rec.ReplacementJobID == job && rec.State != controller.Ec2RecordStateCleanedUp {
					lock.Drop()
					return pause(rec.Operation)
				}
			}
			op, e := d.newID()
			if e == nil {
				_, e = controller.Ec2PrepareInertAttemptLocked(d.recordsRoot, op, row.TargetName, row.Region, row.Account, row.AwsProfile, job, old.LaunchSpec)
			}
			lock.Drop()
			if e != nil {
				return row, false, e
			}
			decision := core.Ec2ProvisionStepDecision(core.Ec2ProvisionStepInput{ReplacementID: row.ReplacementID, CurrentAttemptIndex: row.CurrentAttemptIndex, PlacementCount: len(row.Placements), PreparedOperation: op, PreparedJobID: job, PreparedInert: true})
			if decision.Effect != core.Ec2ProvisionLinkPreparing {
				return row, false, errors.New("invalid EC2 preparation decision")
			}
			next, changed, e := cas(func(next *core.Ec2HostReplacementRecord) {
				disp := core.Ec2AttemptPreparing
				next.CurrentAttemptOperation = &op
				next.CurrentAttemptDisposition = &disp
			})
			if e != nil || !changed {
				return next, false, e
			}
			row = next
			continue
		}
		op := *row.CurrentAttemptOperation
		if row.CurrentAttemptDisposition == nil || !row.CurrentAttemptDisposition.IsValid() {
			lock.Drop()
			return pause(op)
		}
		rec, exists, e := controller.LoadEc2Record(d.recordsRoot, op)
		if e != nil {
			lock.Drop()
			return row, false, e
		}
		disp := *row.CurrentAttemptDisposition
		if disp == core.Ec2AttemptRefusedCleaning || disp == core.Ec2AttemptFailedCleaning {
			if exists {
				cloud := d.cloudFactory(ctx, row)
				e = account(cloud)
				if e == nil {
					e = d.cleanupLocked(ctx, d.recordsRoot, d.configPath, cloud, rec, false)
				}
			}
			lock.Drop()
			if cancelled(e) {
				wake("")
				return row, false, nil
			}
			if e != nil {
				return pause(op)
			}
			cleanedInput := decisionInput()
			cleanedInput.CleanupSettled = true
			cleanupDecision := core.Ec2ProvisionStepDecision(cleanedInput)
			if cleanupDecision.Effect == core.Ec2ProvisionFail {
				msg := l10n.F("EC2 replacement for %s in region %s failed", row.TargetName, row.Region)
				if row.LastError != nil {
					msg = *row.LastError
				}
				return finish(core.Ec2ReplacementPhaseFailed, msg)
			}
			next, changed, e := cas(func(next *core.Ec2HostReplacementRecord) {
				next.CurrentAttemptIndex = cleanupDecision.NextAttemptIndex
				next.CurrentAttemptOperation = nil
				next.CurrentAttemptDisposition = nil
			})
			if e != nil || !changed {
				return next, false, e
			}
			row = next
			continue
		}
		if !exists {
			lock.Drop()
			return pause(op)
		}
		old, matches, e := ec2ProvisionCheckOld(d, row)
		if e != nil {
			lock.Drop()
			if cancelled(e) {
				wake("")
				return row, false, nil
			}
			return row, false, e
		}
		deferred := disp == core.Ec2AttemptDispositionEipDeferred
		standby := disp == core.Ec2AttemptReady || deferred
		if rec.DestroyRequested || rec.InstanceTerminated && !standby || !matches {
			if pre {
				lock.Drop()
				return row, true, nil
			}
			if rec.State != controller.Ec2RecordStateActive && rec.State != controller.Ec2RecordStatePreparing {
				lock.Drop()
				return pause(op)
			}
			if rec.LaunchUncertain || rec.EipAllocationPending {
				lock.Drop()
				return pause(op)
			}
			removed, removeErr := ec2ProvisionRemoveInert(d.recordsRoot, rec)
			e = removeErr
			if e == nil && !removed {
				cloud := d.cloudFactory(ctx, row)
				e = account(cloud)
				if e == nil {
					e = d.cleanupLocked(ctx, d.recordsRoot, d.configPath, cloud, rec, false)
				}
			}
			lock.Drop()
			if cancelled(e) {
				wake("")
				return row, false, nil
			}
			if e != nil {
				return pause(op)
			}
			return finish(core.Ec2ReplacementPhaseCancelled, "")
		}
		attemptInput := decisionInput()
		attemptInput.AttemptExists = true
		attemptInput.HostReady = rec.HostReady
		if rec.InstanceID != nil {
			attemptInput.InstanceID = *rec.InstanceID
		}
		attemptDecision := core.Ec2ProvisionStepDecision(attemptInput)
		if attemptDecision.Effect == core.Ec2ProvisionWait {
			lock.Drop()
			return row, true, nil
		}
		if !pre && (disp == core.Ec2AttemptReady || deferred && attemptDecision.Effect == core.Ec2ProvisionLaunchOrContinue || attemptDecision.Effect == core.Ec2ProvisionReady) {
			// Either type of standby can disappear before the old EIP is released.
			// A terminated record may already have been saved before a crash.
			running, terminated := false, rec.InstanceTerminated
			if !terminated && (rec.HostReady || deferred) {
				running, terminated, e = controller.CheckEc2StandbyRunning(ctx, d.cloudFactory(ctx, row), rec.InstanceID)
				if e != nil {
					lock.Drop()
					if cancelled(e) {
						wake("")
						return row, false, nil
					}
					if _, auth := controller.IsEc2AuthError(e); auth {
						return pause(op)
					}
					return row, false, e
				}
			}
			if !running {
				lock.Drop()
				// Persist RefusedCleaning in the replacement row before marking the
				// standby record terminated so a restart between the two writes
				// always enters cleanup and advances placement rather than treating
				// a Launching+HostReady attempt as a cancelled non-standby.
				next, changed, err := cas(func(next *core.Ec2HostReplacementRecord) {
					cleaning := core.Ec2AttemptRefusedCleaning
					next.CompletedNewOperation = nil
					next.CurrentAttemptDisposition = &cleaning
					next.LastError = nil
				})
				if err != nil || !changed {
					return next, false, err
				}
				if updateLock, lockErr := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName); lockErr == nil {
					if current, ok, loadErr := controller.LoadEc2Record(d.recordsRoot, op); loadErr == nil && ok {
						current.HostReady = false
						if terminated {
							current.InstanceTerminated = true
						}
						if saveErr := current.Save(d.recordsRoot); saveErr != nil {
							slog.Warn("could not update retired EC2 standby record before cleanup", "operation", op, "error", saveErr)
						}
					}
					updateLock.Drop()
				}
				row = next
				continue
			}
		}
		if attemptDecision.Effect == core.Ec2ProvisionReady {
			lock.Drop()
			return ready(op)
		}
		if attemptDecision.Effect == core.Ec2ProvisionPause {
			lock.Drop()
			return pause(op)
		}
		if attemptDecision.Effect == core.Ec2ProvisionMarkLaunching || deferred {
			lock.Drop()
			next, changed, e := cas(func(next *core.Ec2HostReplacementRecord) {
				launching := core.Ec2AttemptLaunching
				next.CurrentAttemptDisposition = &launching
			})
			if e != nil || !changed {
				return next, false, e
			}
			row = next
			continue
		}
		if row.CurrentAttemptIndex < 0 || row.CurrentAttemptIndex >= len(row.Placements) {
			lock.Drop()
			return pause(op)
		}
		cloud := d.cloudFactory(ctx, row)
		e = account(cloud)
		if e != nil {
			lock.Drop()
			if cancelled(e) {
				wake("")
				return row, false, nil
			}
			return pause(op)
		}
		placement := row.Placements[row.CurrentAttemptIndex]
		job := row.ReplacementID + ":" + strconv.Itoa(row.CurrentAttemptIndex)
		result, e := d.provisionLocked(ctx, d.recordsRoot, cloud, d.executorFactory(ctx), controller.Ec2ProvisionPlacementOptions{DeferEipOnLimit: pre, OperationID: op, TargetName: row.TargetName, Region: row.Region, ExpectedAccount: row.Account, AwsProfile: row.AwsProfile, ReplacementJobID: &job, ExcludeOperations: []string{row.OldOperation}, Zone: placement.Zone, InstanceType: placement.InstanceType, LaunchSpec: old.LaunchSpec, AutoReplace: true, Spot: true, ConfigPath: d.configPath})
		lock.Drop()
		if e == nil && result.HostReady {
			return ready(op)
		}
		if cancelled(e) {
			wake("")
			return row, false, nil
		}
		_, authErr := controller.IsEc2AuthError(e)
		if errors.Is(e, controller.ErrEc2ProvisionUncertainEmpty) || authErr {
			return pause(op)
		}
		if result.LaunchUncertain || result.EipAllocationPending {
			return pause(op)
		}
		if pre && errors.Is(e, controller.ErrEc2ProvisionEipDeferred) && result.InstanceID != nil {
			return cas(func(next *core.Ec2HostReplacementRecord) {
				deferred := core.Ec2AttemptDispositionEipDeferred
				next.CurrentAttemptDisposition = &deferred
				next.LastError = nil
			})
		}
		resultInput := decisionInput()
		resultInput.AttemptExists = true
		if result.InstanceID != nil {
			resultInput.InstanceID = *result.InstanceID
		}
		resultInput.PlacementRefused = controller.IsEc2PlacementRefusal(e)
		resultInput.DeterministicFailure = errors.Is(e, controller.ErrEc2ProvisionPostLaunch)
		resultInput.AmbiguousFailure = !resultInput.PlacementRefused && !resultInput.DeterministicFailure
		var nextDisp core.Ec2AttemptDisposition
		switch core.Ec2ProvisionStepDecision(resultInput).Effect {
		case core.Ec2ProvisionMarkRefusedCleaning:
			nextDisp = core.Ec2AttemptRefusedCleaning
		case core.Ec2ProvisionMarkFailedCleaning:
			nextDisp = core.Ec2AttemptFailedCleaning
		default:
			return pause(op)
		}

		next, changed, casErr := cas(func(next *core.Ec2HostReplacementRecord) {
			next.CurrentAttemptDisposition = &nextDisp
			if nextDisp == core.Ec2AttemptFailedCleaning {
				msg := l10n.F("EC2 replacement for %s in region %s failed: %s", row.TargetName, row.Region, fmt.Sprint(e))
				next.LastError = &msg
			}
		})
		if casErr != nil || !changed {
			return next, false, casErr
		}
		row = next
	}
}
