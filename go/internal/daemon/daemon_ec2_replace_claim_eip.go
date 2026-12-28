package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2ClaimEIPDeps struct {
	preprovisionNoticeTime func(string) (time.Time, *ec2RetryEpisode)
	recordsRoot            string
	configPath             string
	cloudFactory           func(context.Context, string, *string) *controller.Ec2Cloud
	executorFactory        func(context.Context) core.CommandExecutor
	isAttached             func(context.Context, string) (bool, error)
	newID                  func() (string, error)
	nowFunc                func() time.Time
	notify                 func(string)
	scheduleRecheck        func(string, time.Duration)
	isSuppressed           func(string) bool
	suppress               func(string)
}
type ec2ClaimResult struct {
	Claimed bool
	// Busy: the lineage's replacement of another operation is still in
	// flight, so this operation's claim must be retried, not dropped.
	Busy bool
	Row  core.Ec2HostReplacementRecord
}

func ec2ClaimEIPDefaults(r *RuntimeState, d ec2ClaimEIPDeps) ec2ClaimEIPDeps {
	if d.preprovisionNoticeTime == nil {
		d.preprovisionNoticeTime = func(string) (time.Time, *ec2RetryEpisode) { return time.Time{}, nil }
	}
	if d.executorFactory == nil {
		d.executorFactory = func(ctx context.Context) core.CommandExecutor {
			return core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
		}
	}
	if d.cloudFactory == nil {
		d.cloudFactory = func(ctx context.Context, region string, profile *string) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&region, profile, d.executorFactory(ctx))
		}
	}
	if d.isAttached == nil {
		d.isAttached = r.lossAffectedWorkerIsAttached
	}
	if d.newID == nil {
		d.newID = func() (string, error) { var b [16]byte; _, err := rand.Read(b[:]); return core.LowerHex(b[:]), err }
	}
	if d.nowFunc == nil {
		d.nowFunc = time.Now
	}
	return d
}
func ec2ClaimEIPDrainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		if core.UpgradeGate().WaitUntilDraining(ctx) == nil {
			cancel()
		}
	}()
	return ctx, cancel
}
func ec2ClaimEIPCancelled(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled)
}
func ec2ClaimEIPProfile(p *string) string {
	if p == nil || *p == "" {
		return "default"
	}
	return *p
}
func ec2ClaimEIPNotice(d ec2ClaimEIPDeps, msg string) {
	if d.notify != nil {
		d.notify(msg)
	}
}
func ec2ClaimEIPAuth(d ec2ClaimEIPDeps, op, target, region string, profile *string, code string) {
	slog.Warn("EC2 automatic replacement stopped: AWS authentication failed", "target_id", target, "operation", op, "region", region, "aws_profile", ec2ClaimEIPProfile(profile), "code", code)
	if d.suppress != nil {
		d.suppress(op)
	}
	ec2ClaimEIPNotice(d, l10n.F("Automatic replacement of %s stopped: AWS authentication failed in %s with profile %s (%s).", target, region, ec2ClaimEIPProfile(profile), code))
}

// ec2BoundToOperation is whether the lineage's managed template is configured
// on operation's host.
func ec2BoundToOperation(cfg core.Config, recordsRoot, lineage, operation string) bool {
	binding, ok := cfg.Ec2ManagedBinding(lineage, recordsRoot)
	return ok && binding.Operation == operation
}

// ec2ImdsMachine is the machine a Spot watcher of operation talks to: the
// first, in ID order, that holds the operation's key and has an enabled
// Podman or Nitro runtime on that key. Machines that only share the key are
// passed over.
func ec2ImdsMachine(cfg core.Config, recordsRoot, operation string) (core.MachineSsh, bool) {
	key := filepath.Join(recordsRoot, operation, "id_ed25519")
	for _, machineID := range slices.Sorted(maps.Keys(cfg.Machines)) {
		machine, ok := cfg.Machines[machineID].(core.MachineSsh)
		if !ok || machine.SSH.IdentityFile == nil || !core.HostPathEqual(*machine.SSH.IdentityFile, key) {
			continue
		}
		for targetID, template := range cfg.MachineRuntimes(machineID) {
			if _, disabled := cfg.DisabledTargets[targetID]; disabled {
				continue
			}
			var ssh core.SshConnection
			switch template := template.(type) {
			case core.TargetTemplateSshPodman:
				ssh = template.SSH
			case core.TargetTemplateSshNitro:
				ssh = template.SSH
			default:
				continue
			}
			if ssh.IdentityFile != nil && core.HostPathEqual(*ssh.IdentityFile, key) {
				return machine, true
			}
		}
	}
	return core.MachineSsh{}, false
}

func ec2ImdsRecordEligible(rec *controller.Ec2Record) bool {
	return rec != nil && rec.State == controller.Ec2RecordStateActive && rec.Spot && !rec.DestroyRequested && !rec.InstanceTerminated && rec.LaunchSpec != nil && (rec.LaunchSpec.Runtime == controller.Ec2Runtime("podman") || rec.LaunchSpec.Runtime == controller.Ec2Runtime("nitro")) && rec.InstanceID != nil
}

// ec2ClaimEIPActive reloads operation's record and reports it only while the
// lineage still owns it: the record names the lineage, is an armed Spot host
// and is the host the lineage's template is configured on.
func ec2ClaimEIPActive(d ec2ClaimEIPDeps, lineage, operation string) (*controller.Ec2Record, bool, error) {
	cfg, err := core.ConfigLoadFrom(d.configPath)
	if err != nil {
		return nil, false, err
	}
	rec, found, err := controller.LoadEc2Record(d.recordsRoot, operation)
	if err != nil || !found {
		return nil, false, err
	}
	return rec, rec.Target == lineage && ec2BoundToOperation(cfg, d.recordsRoot, lineage, operation) && rec.Spot && rec.AutoReplace && !rec.DestroyRequested && rec.LaunchSpec != nil && rec.LaunchSpec.Runtime == controller.Ec2Runtime("podman") && rec.State == controller.Ec2RecordStateActive && rec.InstanceID != nil && *rec.InstanceID != "", nil
}

// ec2ClaimEIPLockActive takes the lineage's lock and revalidates operation's
// record under it. A nil record means the lineage no longer owns the
// operation; the lock is released then. Otherwise the caller drops the lock.
func ec2ClaimEIPLockActive(ctx context.Context, d ec2ClaimEIPDeps, lineage, operation string) (*controller.Ec2Record, *core.FileLock, error) {
	lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, lineage)
	if err != nil {
		return nil, nil, err
	}
	rec, eligible, err := ec2ClaimEIPActive(d, lineage, operation)
	if err != nil || !eligible {
		lock.Drop()
		return nil, nil, err
	}
	return rec, lock, nil
}

// claimEc2HostReplacement claims the replacement of operation's host for the
// lineage its record names, once AWS confirms the Spot interruption.
func claimEc2HostReplacement(ctx context.Context, r *RuntimeState, operation string, spotHint bool, d ec2ClaimEIPDeps) (ec2ClaimResult, error) {
	d = ec2ClaimEIPDefaults(r, d)
	ctx, cancel := ec2ClaimEIPDrainContext(ctx)
	defer cancel()
	result, err := ec2ClaimEIPClaim(ctx, r, operation, spotHint, d)
	if ec2ClaimEIPCancelled(ctx, err) {
		return ec2ClaimResult{}, nil
	}
	return result, err
}
func ec2ClaimEIPClaim(ctx context.Context, r *RuntimeState, operation string, hint bool, d ec2ClaimEIPDeps) (ec2ClaimResult, error) {
	var empty ec2ClaimResult
	named, found, err := controller.LoadEc2Record(d.recordsRoot, operation)
	if err != nil || !found {
		return empty, err
	}
	// The record names the lineage for good. A configured machine's name is
	// never compared with it, so a renamed machine keeps its lineage.
	target := named.Target
	rec, lock, err := ec2ClaimEIPLockActive(ctx, d, target, operation)
	if err != nil || rec == nil {
		return empty, err
	}
	lock.Drop()
	prev, err := store.LoadEc2HostReplacement(target)
	if err != nil {
		return empty, err
	}
	now := d.nowFunc().UTC().Format(time.RFC3339Nano)
	lineage := core.Ec2ClaimLineageDecision(prev, rec.Operation, "probe", now)
	if !lineage.Allowed {
		return ec2ClaimResult{Busy: lineage.Busy}, nil
	}
	if d.isSuppressed != nil && d.isSuppressed(rec.Operation) {
		return empty, nil
	}
	key := filepath.Join(d.recordsRoot, rec.Operation, "id_ed25519")
	cloud := d.cloudFactory(ctx, rec.Region, rec.AwsProfile)
	terminated, err := store.IsEc2OperationTerminated(rec.Operation)
	if err != nil {
		return empty, err
	}
	if !terminated {
		state, err := store.LoadState()
		if err != nil {
			return empty, err
		}
		_, episode := d.preprovisionNoticeTime(rec.Operation)
		pre := episode != nil && !rec.InstanceTerminated
		if capped, _ := core.Ec2SpendCapPeek(lineage.ReapTimestamps, now); capped {
			pre = false
		}
		active := false
		for session := range state.Sessions.Values() {
			if !ec2FenceMatches(session, key) {
				continue
			}
			if !pre {
				attached, err := d.isAttached(ctx, session.ID)
				if err != nil {
					return empty, err
				}
				if attached {
					return empty, nil
				}
			}
			if session.State == core.SessionStateRunning || session.State == core.SessionStateDisconnected {
				active = true
			}
		}
		if pre && active {
			result, err := claimEc2HostPreprovision(ctx, r, d, rec, cloud, now)
			if ec2ClaimEIPCancelled(ctx, err) {
				return result, err
			}
			// Only the operation's serialized runner updates this notice's failure.
			repeated := ec2FailureRepeats(&episode.failure, err)
			if result.Claimed {
				return result, err
			}
			// A placement lookup failure must not prevent confirmed losses from fencing.
			if err != nil {
				slog.Log(ctx, ec2FailureLevel(repeated), "EC2 pre-provision claim failed, checking for Spot termination", "target_id", target, "error", err)
			}
		}
		if !active && !hint {
			return empty, nil
		}
		verdict, err := controller.ConfirmSpotInterruption(ctx, rec, cloud)
		if err != nil {
			return empty, err
		}
		switch v := verdict.(type) {
		case controller.NotTerminated:
			_, stillPre := d.preprovisionNoticeTime(rec.Operation)
			if pre && stillPre != nil && active && d.scheduleRecheck != nil {
				d.scheduleRecheck(rec.Operation, 15*time.Second)
			}
			return empty, nil
		case controller.ShuttingDown:
			if d.scheduleRecheck != nil {
				d.scheduleRecheck(rec.Operation, 15*time.Second)
			}
			return empty, nil
		case controller.UserOrOtherTermination:
			slog.Warn("EC2 automatic replacement stopped: termination was not a Spot interruption", "target_id", target, "operation", rec.Operation, "reason_code", v.ReasonCode)
			if d.suppress != nil {
				d.suppress(rec.Operation)
			}
			ec2ClaimEIPNotice(d, l10n.F("Automatic replacement of %s stopped: instance termination was not a Spot interruption (%s).", target, v.ReasonCode))
			return empty, nil
		case controller.AuthFailed:
			ec2ClaimEIPAuth(d, rec.Operation, target, rec.Region, rec.AwsProfile, v.Code)
			return empty, nil
		case controller.ConfirmedSpot:
		}
	}
	current, lock, err := ec2ClaimEIPLockActive(ctx, d, target, rec.Operation)
	if err != nil || current == nil {
		return empty, err
	}
	terminated, err = store.IsEc2OperationTerminated(current.Operation)
	if err == nil && !terminated {
		err = recordSpotHostTerminatedLocked(current, d.recordsRoot)
	}
	lock.Drop()
	if err != nil {
		return empty, err
	}
	r.markEc2OperationDead(key, target, rec.Operation, "spot interruption confirmed")
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	placements, placementErr := controller.Ec2BuildReplacementPlacements(ctx, cloud, rec.LaunchSpec)
	if ec2ClaimEIPCancelled(ctx, placementErr) {
		return empty, placementErr
	}
	var lastErr *string
	if placementErr != nil {
		var message string
		if code, ok := controller.IsEc2AuthError(placementErr); ok {
			message = l10n.F("Automatic replacement of %s stopped: AWS authentication failed in %s with profile %s (%s).", target, rec.Region, ec2ClaimEIPProfile(rec.AwsProfile), code)
		} else {
			message = l10n.F("EC2 replacement for %s in region %s failed: %s", target, rec.Region, placementErr.Error())
		}
		lastErr = &message
	}
	current, lock, err = ec2ClaimEIPLockActive(ctx, d, target, rec.Operation)
	if err != nil || current == nil {
		return empty, err
	}
	defer lock.Drop()
	result, err := ec2SaveClaim(d, current, now, core.Ec2ReplacementPhaseFencing, placements, lastErr)
	if result.Claimed {
		if result.Row.Phase.IsInFlight() && !result.Row.FenceReleased() {
			r.markEc2OperationDeadReplacing(key, target, rec.Operation, "spot interruption confirmed")
		} else if result.Row.Phase.IsTerminal() {
			r.settleTerminalEc2ReplacementAdmission(d.recordsRoot, result.Row)
		}
	}
	return result, err
}

func claimEc2HostPreprovision(ctx context.Context, r *RuntimeState, d ec2ClaimEIPDeps, rec *controller.Ec2Record, cloud *controller.Ec2Cloud, now string) (ec2ClaimResult, error) {
	placements, err := controller.Ec2BuildReplacementPlacements(ctx, cloud, rec.LaunchSpec)
	if err != nil {
		return ec2ClaimResult{}, err
	}
	current, lock, err := ec2ClaimEIPLockActive(ctx, d, rec.Target, rec.Operation)
	if err != nil || current == nil {
		return ec2ClaimResult{}, err
	}
	defer lock.Drop()
	if current.InstanceTerminated {
		return ec2ClaimResult{}, nil
	}
	noticeAt, fresh := d.preprovisionNoticeTime(rec.Operation)
	if fresh == nil {
		return ec2ClaimResult{}, nil
	}
	startedAt := noticeAt.UTC().Format(time.RFC3339Nano)
	updatedAt := d.nowFunc().UTC().Format(time.RFC3339Nano)
	key := filepath.Join(d.recordsRoot, rec.Operation, "id_ed25519")
	// Publish the replacing block under the runtime owner before writing the
	// durable claim so no launch guard can commit after Preprovisioning starts.
	marked := r.markEc2OperationReplacing(key, rec.Target, rec.Operation, "spot pre-provisioning in progress")
	result, err := ec2SaveClaimWithStart(d, current, startedAt, updatedAt, core.Ec2ReplacementPhasePreprovisioning, placements, nil)
	alreadyBlocking := err == nil && !result.Claimed && result.Row.OldOperation == rec.Operation && core.Ec2ReplacementBlocksAdmission(result.Row.Phase)
	if (!result.Claimed || err != nil) && !alreadyBlocking && marked {
		r.clearEc2OperationReplacing(key)
	}
	return result, err
}

func ec2SaveClaim(d ec2ClaimEIPDeps, rec *controller.Ec2Record, now string, phase core.Ec2HostReplacementPhase, placements []core.Ec2PlacementAttempt, lastErr *string) (ec2ClaimResult, error) {
	return ec2SaveClaimWithStart(d, rec, now, now, phase, placements, lastErr)
}

func ec2SaveClaimWithStart(d ec2ClaimEIPDeps, rec *controller.Ec2Record, startedAt, updatedAt string, phase core.Ec2HostReplacementPhase, placements []core.Ec2PlacementAttempt, lastErr *string) (ec2ClaimResult, error) {
	id, err := d.newID()
	if err != nil {
		return ec2ClaimResult{}, err
	}
	row := core.Ec2HostReplacementRecord{TargetName: rec.Target, ReplacementID: id, OldOperation: rec.Operation, OldInstanceID: *rec.InstanceID, Region: rec.Region, Account: rec.Account, AwsProfile: rec.AwsProfile, Phase: phase, Placements: placements, LastError: lastErr, StartedAt: startedAt, UpdatedAt: updatedAt}
	got, claimed, err := store.ClaimEc2HostReplacement(row)
	busy := false
	if !claimed && got.TargetName != "" {
		busy = core.Ec2ClaimLineageDecision(&got, rec.Operation, id, startedAt).Busy
	}
	return ec2ClaimResult{Claimed: claimed, Busy: busy, Row: got}, err
}

func runEc2ReplacementReleaseEIPPhase(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2ClaimEIPDeps) (core.Ec2HostReplacementRecord, bool, error) {
	d = ec2ClaimEIPDefaults(r, d)
	ctx, cancel := ec2ClaimEIPDrainContext(ctx)
	defer cancel()
	updated, changed, err := ec2ClaimEIPRelease(ctx, r, row, d)
	if ec2ClaimEIPCancelled(ctx, err) {
		return row, false, nil
	}
	return updated, changed, err
}
func ec2ClaimEIPRelease(ctx context.Context, r *RuntimeState, row core.Ec2HostReplacementRecord, d ec2ClaimEIPDeps) (core.Ec2HostReplacementRecord, bool, error) {
	advance := func(phase core.Ec2HostReplacementPhase, msg string) (core.Ec2HostReplacementRecord, bool, error) {
		if op := ec2ReplacementAttempt(row); op != nil && phase != core.Ec2ReplacementPhaseProvisioning {
			phase = core.Ec2ReplacementPhasePaused
			msg += l10n.F(" Clean up the replacement with mj ec2 destroy %s --region %s", *op, row.Region)
		}
		updated, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseReleasingOldEIP, func(current *core.Ec2HostReplacementRecord) error {
			if phase == core.Ec2ReplacementPhasePaused {
				current.PauseAfterFencing()
			} else {
				current.Phase = phase
			}
			current.UpdatedAt = d.nowFunc().UTC().Format(time.RFC3339Nano)
			if msg != "" {
				current.LastError = &msg
			}
			return nil
		})
		if changed && phase != core.Ec2ReplacementPhaseProvisioning {
			for _, c := range updated.SessionsToResume {
				r.wakeMailboxChildParent(c.SessionID)
			}
			if msg != "" {
				ec2ClaimEIPNotice(d, msg)
			}
		}
		if phase != core.Ec2ReplacementPhaseProvisioning {
			return updated, false, err
		}
		return updated, changed, err
	}
	phase, message, err := func() (core.Ec2HostReplacementPhase, string, error) {
		lock, err := controller.Ec2LockTargetContext(ctx, d.recordsRoot, row.TargetName)
		if err != nil {
			return "", "", err
		}
		defer lock.Drop()
		cfg, err := core.ConfigLoadFrom(d.configPath)
		if err != nil {
			return "", "", err
		}
		rec, found, err := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
		if err != nil {
			return "", "", err
		}
		if !found || rec.DestroyRequested || rec.State != controller.Ec2RecordStateActive || !ec2BoundToOperation(cfg, d.recordsRoot, row.TargetName, row.OldOperation) {
			return core.Ec2ReplacementPhaseCancelled, "", nil
		}
		cloud := d.cloudFactory(ctx, row.Region, row.AwsProfile)
		account, err := cloud.Account(ctx)
		if ec2ClaimEIPCancelled(ctx, err) {
			return "", "", err
		}
		if err == nil {
			if account != row.Account || account == "" {
				err = fmt.Errorf("AWS account mismatch: got %s, expected %s", account, row.Account)
				return core.Ec2ReplacementPhasePaused, l10n.F("Automatic replacement of %s paused in %s with profile %s: %s", row.TargetName, row.Region, ec2ClaimEIPProfile(row.AwsProfile), err.Error()), nil
			}
			err = controller.ReleaseEc2OperationEIPsForAllocation(ctx, cloud, row.OldOperation, row.OldInstanceID, rec.EipAllocationID)
		}
		if ec2ClaimEIPCancelled(ctx, err) {
			return "", "", err
		}
		if err != nil {
			phase := core.Ec2ReplacementPhaseFailed
			if _, ok := controller.IsEc2AuthError(err); ok {
				phase = core.Ec2ReplacementPhasePaused
			}
			return phase, l10n.F("Automatic replacement of %s stopped in %s with profile %s: %s", row.TargetName, row.Region, ec2ClaimEIPProfile(row.AwsProfile), err.Error()), nil
		}
		return core.Ec2ReplacementPhaseProvisioning, "", nil
	}()
	if ec2ClaimEIPCancelled(ctx, err) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	return advance(phase, message)
}
