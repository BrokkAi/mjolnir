package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2AdmissionError struct{ target, message string }

func (e *ec2AdmissionError) Error() string {
	if e.message != "" {
		return e.message
	}
	return fmt.Sprintf("target %s EC2 Spot host was terminated or replaced; choose another target such as localhost", e.target)
}

type deadEc2OperationInfo struct {
	TargetName, OldOperation, Reason string
	Unreadable                       bool
}

// Check under the lifecycle admission lock. Spot confirmation can precede
// the durable termination record while a replacement is preprovisioning.
func (o *runtimeStateOwner) sessionOnDeadEc2Host(sessionID string) bool {
	if len(o.deadConfiguredEc2Operations) == 0 {
		return false
	}
	state := &o.controller().State
	session := state.Sessions.GetShared(sessionID)
	if session == nil || session.Target == nil {
		return false
	}
	if session.TargetRuntime == nil {
		ownerID, known := state.EnvironmentOwnerID(sessionID)
		if !known {
			return false
		}
		owner := state.Sessions.GetShared(ownerID)
		if owner == nil {
			return false
		}
		effective := *session
		effective.TargetRuntime = session.RuntimeWithPlacement(ownerID, owner.Target, owner.TargetRuntime)
		session = &effective
	}
	identity, _ := recordedCreateIdentity(session)
	info, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(identity)]
	return ok && !info.Unreadable
}

func canonicalEc2Identity(identity string) string {
	op, ok := core.Ec2IdentityOperation(identity, core.Ec2RecordsDir())
	if !ok {
		return ""
	}
	return filepath.Join(filepath.Clean(core.Ec2RecordsDir()), op, "id_ed25519")
}

func (r *RuntimeState) ec2IdentityForTargetInConfig(cfg *core.Config, targetTemplateID string) string {
	target := cfg.Targets[targetTemplateID]
	if target == nil {
		return ""
	}
	ssh := target.SSHConnection()
	if ssh == nil || ssh.IdentityFile == nil {
		return ""
	}
	return canonicalEc2Identity(*ssh.IdentityFile)
}

func (r *RuntimeState) markEc2OperationDead(identityPath, targetName, oldOperation, reason string) {
	identityPath = canonicalEc2Identity(identityPath)
	if identityPath == "" {
		return
	}
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		if o.deadConfiguredEc2Operations == nil {
			o.deadConfiguredEc2Operations = make(map[string]deadEc2OperationInfo)
		}
		o.deadConfiguredEc2Operations[identityPath] = deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason}
		return struct{}{}
	})
}
func (r *RuntimeState) markEc2OperationUnreadable(identityPath, targetName, oldOperation, reason string) {
	identityPath = canonicalEc2Identity(identityPath)
	if identityPath == "" {
		return
	}
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		if o.deadConfiguredEc2Operations == nil {
			o.deadConfiguredEc2Operations = make(map[string]deadEc2OperationInfo)
		}
		existing, ok := o.deadConfiguredEc2Operations[identityPath]
		if !ok || existing.Unreadable {
			o.deadConfiguredEc2Operations[identityPath] = deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason, Unreadable: true}
		}
		return struct{}{}
	})
}
func (r *RuntimeState) clearEc2OperationDeadAfterReload(identityPath string) {
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		delete(o.deadConfiguredEc2Operations, canonicalEc2Identity(identityPath))
		return struct{}{}
	})
}
func (r *RuntimeState) hasPreSwapAdmissionsForEc2Identity(identityPath string) bool {
	return withOwner(r, func(o *runtimeStateOwner) bool { return o.preSwapAdmissions[canonicalEc2Identity(identityPath)] > 0 })
}
func (r *RuntimeState) acquireEc2AdmissionGuard(cfg *core.Config, targetID string) (func(), error) {
	return r.acquireEc2IdentityGuard(r.ec2IdentityForTargetInConfig(cfg, targetID), targetID, false, false)
}

// A preview, such as Move prepare, holds the same swap exclusion and refuses
// on the same evidence, but changes nothing: what rechecking an unreadable
// record finds, live or terminated, is left for a real admission to act on.
func (r *RuntimeState) acquireEc2PreviewGuard(cfg *core.Config, targetID string) (func(), error) {
	return r.acquireEc2IdentityGuard(r.ec2IdentityForTargetInConfig(cfg, targetID), targetID, false, true)
}

func (r *RuntimeState) acquireRecordedEc2AdmissionGuard(identityPath, targetID string) (func(), error) {
	selected := canonicalEc2Identity(identityPath)
	if selected == "" {
		return func() {}, nil
	}
	return r.acquireEc2IdentityGuard(selected, targetID, true, false)
}

func (r *RuntimeState) acquireEc2IdentityGuard(selected, targetID string, recorded, preview bool) (func(), error) {
	currentIdentity := func(o *runtimeStateOwner) string {
		if recorded {
			return selected
		}
		return r.ec2IdentityForTargetInConfig(&o.controllerField.Config, targetID)
	}
	// staleUnreadable admits past selected's unreadable marker after its
	// record was read again and found live; a dead mark still refuses.
	admitLocked := func(o *runtimeStateOwner, staleUnreadable bool) bool {
		current := currentIdentity(o)
		dead := make(map[string]struct{}, len(o.deadConfiguredEc2Operations))
		for k, info := range o.deadConfiguredEc2Operations {
			if staleUnreadable && k == selected && info.Unreadable {
				continue
			}
			dead[k] = struct{}{}
		}
		if !core.Ec2AdmissionAllowed(selected, current, dead) {
			return false
		}
		if selected != "" {
			if o.preSwapAdmissions == nil {
				o.preSwapAdmissions = make(map[string]int)
			}
			o.preSwapAdmissions[selected]++
		}
		return true
	}
	type decision struct {
		allowed bool
		recheck *deadEc2OperationInfo
	}
	result := withOwner(r, func(o *runtimeStateOwner) decision {
		current := currentIdentity(o)
		if selected != current {
			return decision{}
		}
		if selected != "" {
			if info, blocked := o.deadConfiguredEc2Operations[selected]; blocked {
				if info.Unreadable {
					return decision{recheck: &info}
				}
				return decision{}
			}
			return decision{allowed: true}
		}
		return decision{allowed: admitLocked(o, false)}
	})
	if !result.allowed && result.recheck == nil {
		return nil, &ec2AdmissionError{target: targetID}
	}
	if selected != "" {
		// A confirmed operation stays dead even if its unreadable record was removed.
		op, _ := core.Ec2IdentityOperation(selected, core.Ec2RecordsDir())
		terminated, err := store.IsEc2OperationTerminated(op)
		if err != nil {
			return nil, err
		}
		if info := result.recheck; info != nil && !terminated {
			record, found, err := controller.LoadEc2Record(core.Ec2RecordsDir(), info.OldOperation)
			if err != nil {
				return nil, &ec2AdmissionError{target: targetID, message: fmt.Sprintf("EC2 host %s record %s could not be read: %v", targetID, info.OldOperation, err)}
			}
			if !found {
				return nil, &ec2AdmissionError{target: targetID, message: fmt.Sprintf("EC2 host %s record %s is missing; restore the record before using this target", targetID, info.OldOperation)}
			}
			if record.InstanceTerminated {
				if !preview {
					if err := controller.RecordEc2HostTermination(record); err != nil {
						return nil, err
					}
				}
				terminated = true
			}
		}
		if terminated {
			if info := result.recheck; info != nil && !preview {
				r.markEc2OperationDead(selected, info.TargetName, info.OldOperation, "confirmed terminated")
				if svc := r.ec2Replacement.Load(); svc != nil {
					svc.wakes.wake(info.TargetName, false)
				}
			}
			return nil, &ec2AdmissionError{target: targetID}
		}
		allowed := withOwner(r, func(o *runtimeStateOwner) bool {
			current, ok := o.deadConfiguredEc2Operations[selected]
			stale := result.recheck != nil && ok && current.Unreadable
			// A preview leaves the marker for the next real admission to recheck.
			if stale && !preview {
				delete(o.deadConfiguredEc2Operations, selected)
			}
			return admitLocked(o, stale)
		})
		if !allowed {
			return nil, &ec2AdmissionError{target: targetID}
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if selected != "" {
				withOwner(r, func(o *runtimeStateOwner) struct{} {
					o.preSwapAdmissions[selected]--
					if o.preSwapAdmissions[selected] == 0 {
						delete(o.preSwapAdmissions, selected)
					}
					return struct{}{}
				})
				r.wakeDeadHostRetirementForIdentity(selected)
			}
		})
	}, nil
}

// Failed placement history is CleanedUp too, but has no terminated instance.
// Do not wait on a live provisioning operation during startup.
func removeImportedEc2Termination(root string, record *controller.Ec2Record) error {
	if record.State != controller.Ec2RecordStateCleanedUp || !record.InstanceTerminated {
		return nil
	}
	lock, locked, err := controller.Ec2TryLockTarget(root, record.Target)
	if err != nil || !locked {
		return err
	}
	defer lock.Drop()
	current, found, err := controller.LoadEc2Record(root, record.Operation)
	if err != nil || !found || current.Target != record.Target || current.State != controller.Ec2RecordStateCleanedUp || !current.InstanceTerminated {
		return err
	}
	// RecordEc2HostTermination can be a no-op before the store exists.
	recorded, err := store.IsEc2OperationTerminated(current.Operation)
	if err != nil || !recorded {
		return err
	}
	return controller.Ec2RemoveInactiveRecordLocked(root, current)
}

func (r *RuntimeState) hydrateDeadConfiguredEc2Operations(ctx context.Context) error {
	// Older builds kept termination evidence only in resources.json.
	root := core.Ec2RecordsDir()
	if err := controller.CheckEc2RecordsOwner(root); err != nil {
		slog.Warn("EC2 records ownership check returned a warning", "error", err)
		if worded, ok := err.(l10n.Worded); ok {
			r.pushNoticeMsg("", worded.Words())
		}
	}
	records, failures, err := controller.Ec2RecordsTolerant(root)
	if err != nil {
		slog.Warn("could not scan EC2 records for terminated hosts", "error", err)
	}
	for _, failure := range failures {
		slog.Warn("could not read EC2 record for termination import", "path", failure.Path, "error", failure.Err)
	}
	for i := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := controller.RecordEc2HostTermination(&records[i]); err != nil {
			if errors.Is(err, store.ErrEc2TerminationConflict) {
				slog.Warn("could not import EC2 termination; conflicting metadata", "operation", records[i].Operation, "error", err)
				r.pushNotice("", l10n.F("EC2 host record %s conflicts with recorded termination metadata: %s", records[i].Operation, err.Error()))
				continue
			}
			return fmt.Errorf("import EC2 termination %s: %w", records[i].Operation, err)
		}
		if err := removeImportedEc2Termination(root, &records[i]); err != nil {
			slog.Warn("could not remove imported EC2 record; startup will retry", "operation", records[i].Operation, "error", err)
		}
	}

	cfg := withOwner(r, func(o *runtimeStateOwner) core.Config { return o.controllerField.Config })
	for name, machine := range cfg.Machines {
		if err := ctx.Err(); err != nil {
			return err
		}
		ssh, ok := machine.(core.MachineSsh)
		if !ok || ssh.SSH.IdentityFile == nil {
			continue
		}
		identity := canonicalEc2Identity(*ssh.SSH.IdentityFile)
		if identity == "" {
			continue
		}
		operation := filepath.Base(filepath.Dir(identity))
		row, err := store.LoadEc2HostReplacement(string(name))
		if err != nil {
			return err
		}
		terminated, termErr := store.IsEc2OperationTerminated(operation)
		if termErr != nil {
			return termErr
		}
		if terminated {
			r.markEc2OperationDead(identity, string(name), operation, "confirmed terminated")
			continue
		}
		record, _, err := controller.LoadEc2Record(core.Ec2RecordsDir(), operation)
		if row != nil && row.OldOperation == operation && (ec2PreprovisionFenced(*row) || core.Ec2ReplacementBlocksAdmission(row.Phase) && !ec2StoppedBeforeConfirmation(row, record)) {
			r.markEc2OperationDead(identity, string(name), operation, "replacement in progress")
		}
		if err != nil {
			slog.Warn("could not read EC2 host record during startup hydration; blocking target", "target_id", string(name), "operation", operation, "error", err)
			r.pushNotice("", l10n.F("EC2 host %s record %s could not be read: %s", string(name), operation, err.Error()))
			r.markEc2OperationUnreadable(identity, string(name), operation, "unreadable EC2 record")
			continue
		}
	}
	return nil
}

// Pauses and cancellations can now occur on either side of confirmation.
// Termination is recorded before fencing, so a live record resolves this
// ambiguity without changing the persisted format of existing replacements.
func ec2StoppedBeforeConfirmation(row *core.Ec2HostReplacementRecord, rec *controller.Ec2Record) bool {
	return (row.PausedBeforeFencing() || row.Phase == core.Ec2ReplacementPhaseCancelled) && ec2ImdsRecordEligible(rec)
}

// A fence transaction can commit before the provisioning lock is available
// to record the termination. Resume candidates only come from that transaction.
func ec2PreprovisionFenced(row core.Ec2HostReplacementRecord) bool {
	return row.Phase == core.Ec2ReplacementPhasePreprovisioning && len(row.SessionsToResume) > 0
}
