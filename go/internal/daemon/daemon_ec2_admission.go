package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2AdmissionError struct {
	target, message string
	replacing       bool
}

func (e *ec2AdmissionError) Error() string { return e.message }
func ec2AdmissionRefusal(target string, replacing bool, words l10n.Message) error {
	return core.RefusalPreconditionMsg(words).Wrap(&ec2AdmissionError{target: target, replacing: replacing, message: words.English()})
}
func ec2ReplacingRefusal(target string) error {
	return ec2AdmissionRefusal(target, true, l10n.Msg("EC2 host replacement for target %s is in progress; retry shortly or choose another target", target))
}
func ec2TerminatedRefusal(target string) error {
	return ec2AdmissionRefusal(target, false, l10n.Msg("target %s EC2 Spot host was terminated or replaced; choose another target such as localhost", target))
}
func ec2UnreadableRecordRefusal(target, operation string, err error) error {
	return ec2AdmissionRefusal(target, false, l10n.Msg("EC2 host %s record %s could not be read: %s", target, operation, err.Error()))
}
func ec2MissingRecordRefusal(target, operation string) error {
	return ec2AdmissionRefusal(target, false, l10n.Msg("EC2 host %s record %s is missing; restore the record before using this target", target, operation))
}

type ec2OperationBlockKind uint8

const (
	ec2OperationDead ec2OperationBlockKind = iota
	ec2OperationReplacing
	ec2OperationUnreadable
)

type deadEc2OperationInfo struct {
	TargetName, OldOperation, Reason string
	Kind                             ec2OperationBlockKind
	Replacing                        bool
}

func (o *runtimeStateOwner) ec2BlockedRefusal(target, selected, current string) error {
	for _, key := range []string{selected, current} {
		if info := o.deadConfiguredEc2Operations[key]; info.Kind == ec2OperationReplacing || info.Replacing {
			return ec2ReplacingRefusal(target)
		}
	}
	return ec2TerminatedRefusal(target)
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
	return ok && info.Kind == ec2OperationDead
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
	r.markEc2Operation(identityPath, deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason, Kind: ec2OperationDead, Replacing: false})
}
func (r *RuntimeState) markEc2OperationDeadReplacing(identityPath, targetName, oldOperation, reason string) {
	r.markEc2Operation(identityPath, deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason, Kind: ec2OperationDead, Replacing: true})
}
func (r *RuntimeState) markEc2OperationReplacing(identityPath, targetName, oldOperation, reason string) bool {
	return r.markEc2Operation(identityPath, deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason, Kind: ec2OperationReplacing, Replacing: true})
}
func (r *RuntimeState) markEc2OperationUnreadable(identityPath, targetName, oldOperation, reason string) {
	r.markEc2Operation(identityPath, deadEc2OperationInfo{TargetName: targetName, OldOperation: oldOperation, Reason: reason, Kind: ec2OperationUnreadable, Replacing: false})
}

func (r *RuntimeState) markEc2Operation(identityPath string, info deadEc2OperationInfo) bool {
	key := canonicalEc2Identity(identityPath)
	if key == "" {
		return false
	}
	return withOwner(r, func(o *runtimeStateOwner) bool {
		if o.deadConfiguredEc2Operations == nil {
			o.deadConfiguredEc2Operations = make(map[string]deadEc2OperationInfo)
		}
		if old, ok := o.deadConfiguredEc2Operations[key]; !ok || old.Kind == ec2OperationUnreadable || info.Kind == ec2OperationDead {
			o.deadConfiguredEc2Operations[key] = info
			return true
		}
		return false
	})
}
func (r *RuntimeState) clearEc2OperationReplacing(identityPath string) {
	key := canonicalEc2Identity(identityPath)
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		if info, ok := o.deadConfiguredEc2Operations[key]; ok && info.Kind == ec2OperationReplacing {
			delete(o.deadConfiguredEc2Operations, key)
		}
		return struct{}{}
	})
}
func (r *RuntimeState) settleTerminalEc2ReplacementAdmission(root string, row core.Ec2HostReplacementRecord) {
	key := filepath.Join(root, row.OldOperation, "id_ed25519")
	if row.Phase == core.Ec2ReplacementPhasePreprovisionAborted || row.PausedBeforeFencing() {
		r.clearEc2OperationReplacing(key)
		return
	}
	if row.Phase == core.Ec2ReplacementPhaseCancelled || row.Phase == core.Ec2ReplacementPhasePaused || row.Phase == core.Ec2ReplacementPhaseFailed {
		key = canonicalEc2Identity(key)
		withOwner(r, func(o *runtimeStateOwner) struct{} {
			if info, ok := o.deadConfiguredEc2Operations[key]; ok && info.Kind == ec2OperationDead {
				info.Replacing = false
				o.deadConfiguredEc2Operations[key] = info
			} else if info.Kind == ec2OperationReplacing && row.Phase == core.Ec2ReplacementPhaseCancelled {
				delete(o.deadConfiguredEc2Operations, key)
			}
			return struct{}{}
		})
	}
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
			if staleUnreadable && k == selected && info.Kind == ec2OperationUnreadable {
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
		refusal error
		recheck *deadEc2OperationInfo
	}
	result := withOwner(r, func(o *runtimeStateOwner) decision {
		current := currentIdentity(o)
		if selected != current {
			return decision{refusal: o.ec2BlockedRefusal(targetID, selected, current)}
		}
		if info, blocked := o.deadConfiguredEc2Operations[selected]; blocked {
			if info.Kind == ec2OperationUnreadable {
				return decision{recheck: &info}
			}
			return decision{refusal: o.ec2BlockedRefusal(targetID, selected, current)}
		}
		return decision{}
	})
	if result.refusal != nil {
		return nil, result.refusal
	}
	if selected != "" {
		// A preview reads what the marker hid but acts on nothing.
		terminated, err := r.ec2OperationTerminated(selected, targetID, result.recheck, !preview)
		if err != nil {
			return nil, err
		}

		unblocked := false
		refusal := withOwner(r, func(o *runtimeStateOwner) error {
			if terminated {
				return o.ec2BlockedRefusal(targetID, selected, currentIdentity(o))
			}
			current, ok := o.deadConfiguredEc2Operations[selected]
			stale := result.recheck != nil && ok && current.Kind == ec2OperationUnreadable
			// A preview leaves the marker for the next real admission to recheck.
			if stale && !preview {
				delete(o.deadConfiguredEc2Operations, selected)
				unblocked = true
			}
			if !admitLocked(o, stale) {
				return o.ec2BlockedRefusal(targetID, selected, currentIdentity(o))
			}
			return nil
		})
		// Startup starts Spot watchers only for records it could read.
		if unblocked && r.ec2ImdsReconcile != nil {
			r.ec2ImdsReconcile.NotifyOne()
		}
		if refusal != nil {
			return nil, refusal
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

// ec2OperationTerminated is whether selected's host is terminated. A
// confirmed operation stays dead even if its unreadable record was removed.
// With unreadable, the marker startup left, it reads the record again: a
// read failure or a missing record is a refusal that keeps the marker. When
// act is set, a termination found is recorded, the marker becomes the dead
// mark and replacement is woken; act is for a real admission and for the
// recheck after startup, never for a preview.
func (r *RuntimeState) ec2OperationTerminated(selected, targetID string, unreadable *deadEc2OperationInfo, act bool) (bool, error) {
	op, _ := core.Ec2IdentityOperation(selected, core.Ec2RecordsDir())
	terminated, err := store.IsEc2OperationTerminated(op)
	if err != nil || unreadable == nil {
		return terminated, err
	}
	if !terminated {
		record, found, err := controller.LoadEc2Record(core.Ec2RecordsDir(), unreadable.OldOperation)
		if err != nil {
			return false, ec2UnreadableRecordRefusal(targetID, unreadable.OldOperation, err)
		}
		if !found {
			return false, ec2MissingRecordRefusal(targetID, unreadable.OldOperation)
		}
		if !record.InstanceTerminated {
			return false, nil
		}
		if act {
			if err := controller.RecordEc2HostTermination(record); err != nil {
				return false, err
			}
		}
	}
	if act {
		if machine, changed := r.settleUnreadableEc2Operation(selected, *unreadable, true); changed && machine != "" {
			if svc := r.ec2Replacement.Load(); svc != nil {
				if replaceable := core.Ec2RecordOperation(selected, svc.cfg.recordsRoot); replaceable != "" {
					svc.wakes.wake(replaceable, false)
				}
			}
		}
	}
	return true, nil
}

// settleUnreadableEc2Operation ends identity's unreadable marker after its
// record was read again, and reports whether it changed anything. A live
// read removes only a marker that is still unreadable, so it never undoes a
// dead mark. A termination, already stored, marks the host dead under the
// machine that names identity now, which it returns for the replacement
// wake. It also marks a host whose marker a concurrent live read just
// removed, as long as a machine still names identity; with none, a swap has
// moved the machine on or nothing uses the host, and the stored termination
// alone refuses admissions.
func (r *RuntimeState) settleUnreadableEc2Operation(identity string, unreadable deadEc2OperationInfo, dead bool) (string, bool) {
	type settled struct {
		machine string
		changed bool
	}
	result := withOwner(r, func(o *runtimeStateOwner) settled {
		existing, ok := o.deadConfiguredEc2Operations[identity]
		if !dead {
			if !ok || existing.Kind != ec2OperationUnreadable {
				return settled{}
			}
			delete(o.deadConfiguredEc2Operations, identity)
			return settled{changed: true}
		}
		if ok && existing.Kind != ec2OperationUnreadable {
			return settled{}
		}
		machine, configured := ec2MachineWithIdentity(o.controllerField.Config.Machines, identity, unreadable.TargetName)
		mark := deadEc2OperationInfo{TargetName: machine, OldOperation: unreadable.OldOperation, Reason: "confirmed terminated"}
		switch {
		case ok && !configured:
			mark.TargetName = existing.TargetName
		case !ok && !configured:
			return settled{}
		}
		if ok {
			mark.OldOperation = existing.OldOperation
		}
		o.deadConfiguredEc2Operations[identity] = mark
		return settled{machine: machine, changed: true}
	})
	return result.machine, result.changed
}

// recheckUnreadableEc2Operations reads again each record that startup could
// not read and acts on what it finds as a restart would. It reports whether
// any record is still unreadable or missing, so the caller retries. Read
// failures were reported at startup and stay at DEBUG; warned holds the last
// other failure per record, which is logged once.
func (r *RuntimeState) recheckUnreadableEc2Operations(ctx context.Context, warned map[string]string) bool {
	type unreadable struct {
		identity string
		info     deadEc2OperationInfo
	}
	// Every marker is read again, whether or not a machine names it now:
	// sessions reach a host through their recorded placement too.
	pending := withOwner(r, func(o *runtimeStateOwner) []unreadable {
		var pending []unreadable
		for identity, info := range o.deadConfiguredEc2Operations {
			if info.Kind == ec2OperationUnreadable {
				pending = append(pending, unreadable{identity, info})
			}
		}
		return pending
	})
	retry := false
	for _, u := range pending {
		if ctx.Err() != nil {
			return true
		}
		terminated, err := r.ec2OperationTerminated(u.identity, u.info.TargetName, &u.info, true)
		if err != nil {
			retry = true
			var refusal *ec2AdmissionError
			if errors.As(err, &refusal) {
				slog.Debug("EC2 host record still cannot be read", "target_id", u.info.TargetName, "operation", u.info.OldOperation, "error", err)
			} else if detail := err.Error(); warned[u.identity] != detail {
				slog.Warn("could not act on EC2 host record read again; retrying", "target_id", u.info.TargetName, "operation", u.info.OldOperation, "error", err)
				warned[u.identity] = detail
			}
			continue
		}
		delete(warned, u.identity)
		if terminated {
			slog.Info("EC2 host record read again; host terminated", "target_id", u.info.TargetName, "operation", u.info.OldOperation)
		} else if _, changed := r.settleUnreadableEc2Operation(u.identity, u.info, false); changed {
			slog.Info("EC2 host record read again; target unblocked", "target_id", u.info.TargetName, "operation", u.info.OldOperation)
			if r.ec2ImdsReconcile != nil {
				r.ec2ImdsReconcile.NotifyOne()
			}
		}
	}
	return retry
}

// ec2MachineWithIdentity names the SSH machine whose identity file is
// identity, preferring name and otherwise the first in sorted order.
func ec2MachineWithIdentity(machines map[core.MachineID]core.Machine, identity, name string) (string, bool) {
	matches := func(machine core.Machine) bool {
		ssh, ok := machine.(core.MachineSsh)
		return ok && ssh.SSH.IdentityFile != nil && canonicalEc2Identity(*ssh.SSH.IdentityFile) == identity
	}
	if matches(machines[core.MachineID(name)]) {
		return name, true
	}
	for _, id := range slices.Sorted(maps.Keys(machines)) {
		if matches(machines[id]) {
			return string(id), true
		}
	}
	return "", false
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
		row, err := store.LoadEc2HostReplacementForOperation(operation)
		if err != nil {
			return err
		}
		terminated, termErr := store.IsEc2OperationTerminated(operation)
		if termErr != nil {
			return termErr
		}
		markDead := r.markEc2OperationDead
		if row != nil && row.Phase.IsInFlight() && !row.FenceReleased() {
			markDead = r.markEc2OperationDeadReplacing
		}
		if terminated {
			markDead(identity, string(name), operation, "confirmed terminated")
			continue
		}
		record, _, err := controller.LoadEc2Record(core.Ec2RecordsDir(), operation)
		if row != nil && (ec2PreprovisionFenced(*row) || core.Ec2ReplacementMarksHostDead(row.Phase) && !ec2StoppedBeforeConfirmation(row, record)) {
			markDead(identity, string(name), operation, "replacement in progress")
		} else if row != nil && row.Phase == core.Ec2ReplacementPhasePreprovisioning {
			r.markEc2OperationReplacing(identity, string(name), operation, "spot pre-provisioning in progress")
		}
		if err != nil {
			slog.Warn("could not read EC2 host record during startup hydration; blocking target", "target_id", string(name), "operation", operation, "error", err)
			r.pushNoticef("", "EC2 host %s record %s could not be read: %s", string(name), operation, err)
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
