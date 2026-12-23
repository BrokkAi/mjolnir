package core

import (
	"context"
	"errors"
	"strconv"
	"time"
)

// Ec2HostReplacementPhase is a durable replacement phase.
type Ec2HostReplacementPhase string

const (
	Ec2ReplacementPhaseFencing          Ec2HostReplacementPhase = "fencing"
	Ec2ReplacementPhaseReleasingOldEIP  Ec2HostReplacementPhase = "releasing_old_eip"
	Ec2ReplacementPhaseProvisioning     Ec2HostReplacementPhase = "provisioning"
	Ec2ReplacementPhaseSwappingTarget   Ec2HostReplacementPhase = "swapping_target"
	Ec2ReplacementPhaseResumingSessions Ec2HostReplacementPhase = "resuming_sessions"
	Ec2ReplacementPhaseCleaningOldHost  Ec2HostReplacementPhase = "cleaning_old_host"
	Ec2ReplacementPhaseCompleted        Ec2HostReplacementPhase = "completed"
	Ec2ReplacementPhaseFailed           Ec2HostReplacementPhase = "failed"
	Ec2ReplacementPhasePaused           Ec2HostReplacementPhase = "paused"
	Ec2ReplacementPhaseCancelled        Ec2HostReplacementPhase = "cancelled"
)

func (p Ec2HostReplacementPhase) IsTerminal() bool {
	return p == Ec2ReplacementPhaseCompleted || p == Ec2ReplacementPhaseFailed || p == Ec2ReplacementPhasePaused || p == Ec2ReplacementPhaseCancelled
}
func (p Ec2HostReplacementPhase) IsInFlight() bool {
	switch p {
	case Ec2ReplacementPhaseFencing, Ec2ReplacementPhaseReleasingOldEIP, Ec2ReplacementPhaseProvisioning, Ec2ReplacementPhaseSwappingTarget, Ec2ReplacementPhaseResumingSessions, Ec2ReplacementPhaseCleaningOldHost:
		return true
	case Ec2ReplacementPhaseCompleted, Ec2ReplacementPhaseFailed, Ec2ReplacementPhasePaused, Ec2ReplacementPhaseCancelled:
		return false
	}
	return false
}
func (p Ec2HostReplacementPhase) IsValid() bool { return p.IsInFlight() || p.IsTerminal() }

// Ec2AttemptDisposition records the durable state of a placement attempt.
type Ec2AttemptDisposition string

const (
	Ec2AttemptPreparing       Ec2AttemptDisposition = "preparing"
	Ec2AttemptLaunching       Ec2AttemptDisposition = "launching"
	Ec2AttemptRefusedCleaning Ec2AttemptDisposition = "refused_cleaning"
	Ec2AttemptFailedCleaning  Ec2AttemptDisposition = "failed_cleaning"
	Ec2AttemptReady           Ec2AttemptDisposition = "ready"
)

func (d Ec2AttemptDisposition) IsValid() bool {
	switch d {
	case Ec2AttemptPreparing, Ec2AttemptLaunching, Ec2AttemptRefusedCleaning, Ec2AttemptFailedCleaning, Ec2AttemptReady:
		return true
	}
	return false
}

// Ec2PlacementAttempt identifies one entry in the placement queue.
type Ec2PlacementAttempt struct {
	Zone         string `json:"zone"`
	InstanceType string `json:"instance_type"`
}

// Ec2ResumeCandidate records the version admitted for automatic resume.
type Ec2ResumeCandidate struct {
	SessionID         string `json:"session_id"`
	ExpectedUpdatedAt string `json:"expected_updated_at"`
}

// Ec2HostReplacementRecord is the durable state of one host replacement.
type Ec2HostReplacementRecord struct {
	TargetName, ReplacementID, OldOperation, OldInstanceID, Region, Account string
	AwsProfile, CompletedNewOperation                                       *string
	CurrentAttemptIndex                                                     int
	CurrentAttemptOperation                                                 *string
	CurrentAttemptDisposition                                               *Ec2AttemptDisposition
	Phase                                                                   Ec2HostReplacementPhase
	StartedAt, UpdatedAt                                                    string
	Placements                                                              []Ec2PlacementAttempt
	SessionsToResume                                                        []Ec2ResumeCandidate
	ResumedSessions                                                         map[string]string
	ReapTimestamps                                                          []string
	LastError                                                               *string
}

// Ec2ClaimDecision describes whether a replacement can claim a target.
type Ec2ClaimDecision struct {
	Allowed                                bool
	ReplacementID, OldOperation, StartedAt string
	ReapTimestamps                         []string
}

// Ec2ClaimLineageDecision checks ownership and carries forward matching lineage.
func Ec2ClaimLineageDecision(prev *Ec2HostReplacementRecord, oldOp, newReplacementID, nowRFC3339 string) Ec2ClaimDecision {
	d := Ec2ClaimDecision{Allowed: true, ReplacementID: newReplacementID, OldOperation: oldOp, StartedAt: nowRFC3339}
	if prev != nil {
		if prev.OldOperation == oldOp {
			d.Allowed = false
			return d
		}
		if prev.Phase.IsInFlight() {
			d.Allowed = false
			return d
		}
		if prev.Phase == Ec2ReplacementPhaseCompleted && prev.CompletedNewOperation != nil && *prev.CompletedNewOperation == oldOp {
			d.ReapTimestamps = append([]string(nil), prev.ReapTimestamps...)
		}
	}
	return d
}
func ec2ReapTime(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

// Ec2SpendCapDecision prunes the reap window and decides whether another reap is allowed.
func Ec2SpendCapDecision(ts []string, nowRFC3339 string) (bool, []string) {
	now, err := ec2ReapTime(nowRFC3339)
	if err != nil {
		return true, append([]string(nil), ts...)
	}
	recent := make([]string, 0, len(ts)+1)
	for _, s := range ts {
		t, e := ec2ReapTime(s)
		if e != nil {
			return true, append([]string(nil), ts...)
		}
		if !t.Before(now.Add(-time.Hour)) {
			recent = append(recent, s)
		}
	}
	if len(recent) >= 2 {
		return true, recent
	}
	return false, append(recent, nowRFC3339)
}

// Ec2ProvisionEffect identifies the next placement action.
type Ec2ProvisionEffect int

const (
	Ec2ProvisionPause Ec2ProvisionEffect = iota
	Ec2ProvisionCancel
	Ec2ProvisionSweepAndPrepare
	Ec2ProvisionLinkPreparing
	Ec2ProvisionMarkLaunching
	Ec2ProvisionLaunchOrContinue
	Ec2ProvisionRecoverInstance
	Ec2ProvisionRecoverEIP
	Ec2ProvisionMarkRefusedCleaning
	Ec2ProvisionMarkFailedCleaning
	Ec2ProvisionCleanAttempt
	Ec2ProvisionAdvancePlacement
	Ec2ProvisionFail
	Ec2ProvisionReady
	Ec2ProvisionWait
)

// Ec2ProvisionStepInput contains the locked snapshot used for a placement decision.
type Ec2ProvisionStepInput struct {
	ReplacementID                                                                       string
	CurrentAttemptIndex, PlacementCount                                                 int
	CurrentAttemptOperation                                                             *string
	Disposition                                                                         *Ec2AttemptDisposition
	AttemptExists, OrphanPreparing, OrphanInert                                         bool
	OrphanJobID, PreparedOperation, PreparedJobID                                       string
	PreparedInert                                                                       bool
	DestroyRequested, ConfigChanged, AuthFailed, AccountMismatch, Cancelled             bool
	LaunchUncertain, EipAllocationPending                                               bool
	InstanceID, InventoryInstanceID, EipAllocationID, InventoryEipAllocationID          string
	PlacementRefused, DeterministicFailure, AmbiguousFailure, CleanupSettled, HostReady bool
}

// Ec2ProvisionDecision describes the next placement action and its identifiers.
type Ec2ProvisionDecision struct {
	Effect                                   Ec2ProvisionEffect
	Operation, RecoveredID, ReplacementJobID string
	NextAttemptIndex                         int
}

// Ec2ProvisionStepDecision chooses a single recoverable placement action.
func Ec2ProvisionStepDecision(i Ec2ProvisionStepInput) Ec2ProvisionDecision {
	d := Ec2ProvisionDecision{Effect: Ec2ProvisionPause, NextAttemptIndex: i.CurrentAttemptIndex, ReplacementJobID: i.ReplacementID + ":" + strconv.Itoa(i.CurrentAttemptIndex)}
	if i.CurrentAttemptOperation != nil {
		d.Operation = *i.CurrentAttemptOperation
	}
	if i.Cancelled {
		d.Effect = Ec2ProvisionWait
		return d
	}
	if i.AuthFailed || i.AccountMismatch {
		return d
	}
	if i.DestroyRequested || i.ConfigChanged {
		d.Effect = Ec2ProvisionCancel
		return d
	}
	if i.CurrentAttemptOperation == nil {
		if i.CurrentAttemptIndex < 0 {
			return d
		}
		if i.CurrentAttemptIndex >= i.PlacementCount {
			d.Effect = Ec2ProvisionFail
			return d
		}
		if i.OrphanPreparing && (!i.OrphanInert || i.OrphanJobID != d.ReplacementJobID) {
			return d
		}
		if i.PreparedOperation != "" && !i.OrphanPreparing {
			if !i.PreparedInert || i.PreparedJobID != d.ReplacementJobID {
				return d
			}
			d.Operation = i.PreparedOperation
			d.Effect = Ec2ProvisionLinkPreparing
		} else {
			d.Effect = Ec2ProvisionSweepAndPrepare
		}
		return d
	}
	if i.Disposition == nil || !i.Disposition.IsValid() {
		return d
	}
	switch *i.Disposition {
	case Ec2AttemptRefusedCleaning:
		if i.CleanupSettled {
			d.Effect = Ec2ProvisionAdvancePlacement
			d.NextAttemptIndex++
		} else {
			d.Effect = Ec2ProvisionCleanAttempt
		}
		return d
	case Ec2AttemptFailedCleaning:
		if i.CleanupSettled {
			d.Effect = Ec2ProvisionFail
		} else {
			d.Effect = Ec2ProvisionCleanAttempt
		}
		return d
	case Ec2AttemptPreparing, Ec2AttemptLaunching, Ec2AttemptReady:
		if !i.AttemptExists {
			return d
		}
	}
	if *i.Disposition == Ec2AttemptReady && !i.HostReady {
		return d
	}
	if i.HostReady {
		d.Effect = Ec2ProvisionReady
		return d
	}
	if *i.Disposition == Ec2AttemptPreparing {
		d.Effect = Ec2ProvisionMarkLaunching
		return d
	}
	if i.LaunchUncertain {
		d.RecoveredID = i.InstanceID
		if d.RecoveredID == "" {
			d.RecoveredID = i.InventoryInstanceID
		}
		if d.RecoveredID == "" {
			return d
		}
		d.Effect = Ec2ProvisionRecoverInstance
		return d
	}
	if i.EipAllocationPending {
		d.RecoveredID = i.EipAllocationID
		if d.RecoveredID == "" {
			d.RecoveredID = i.InventoryEipAllocationID
		}
		if d.RecoveredID == "" {
			return d
		}
		d.Effect = Ec2ProvisionRecoverEIP
		return d
	}
	if i.AmbiguousFailure {
		return d
	}
	if i.PlacementRefused && i.InstanceID == "" {
		d.Effect = Ec2ProvisionMarkRefusedCleaning
		return d
	}
	if i.DeterministicFailure {
		d.Effect = Ec2ProvisionMarkFailedCleaning
		return d
	}
	d.Effect = Ec2ProvisionLaunchOrContinue
	return d
}

// Ec2SwapEffect identifies the action for the target swap.
type Ec2SwapEffect int

const (
	Ec2SwapEffectPauseForManualCleanup Ec2SwapEffect = iota
	Ec2SwapEffectProceed
	Ec2SwapEffectAlreadySwappedRollForward
	Ec2SwapEffectCancelNewAttemptDestroyed
)

// Ec2SwapInput contains the locked old and new target facts.
type Ec2SwapInput struct{ MachineMatchesOld, TargetMatchesOld, MachineMatchesNew, TargetMatchesNew, OldDestroyRequested, NewRecordMissingOrDestroyed, HostReady bool }

// Ec2SwapDecision checks both configuration entries and swap prerequisites.
func Ec2SwapDecision(i Ec2SwapInput) Ec2SwapEffect {
	if i.MachineMatchesNew && i.TargetMatchesNew {
		if i.NewRecordMissingOrDestroyed || !i.HostReady {
			return Ec2SwapEffectPauseForManualCleanup
		}
		return Ec2SwapEffectAlreadySwappedRollForward
	}
	if !i.MachineMatchesOld || !i.TargetMatchesOld {
		return Ec2SwapEffectPauseForManualCleanup
	}
	if i.NewRecordMissingOrDestroyed {
		return Ec2SwapEffectCancelNewAttemptDestroyed
	}
	if i.OldDestroyRequested || !i.HostReady {
		return Ec2SwapEffectPauseForManualCleanup
	}
	return Ec2SwapEffectProceed
}

// Ec2FenceDecision identifies the fencing action for a member.
type Ec2FenceDecision int

const (
	Ec2FenceSkipContestedGroup Ec2FenceDecision = iota
	Ec2FenceDeferBusyLease
	Ec2FenceIgnoreAlreadyReclaimedOrNilTarget
	Ec2FenceRetireToErrorAutoResume
	Ec2FenceRetireToErrorManualOnly
	Ec2FenceRetireToLostNotifyParent
	Ec2FenceRetireToLostParkedSuppressed
	Ec2FenceRetireToLostReviewer
)

// Ec2FenceMemberInput contains the admitted group and member facts.
type Ec2FenceMemberInput struct{ Contested, BusyLease, Reclaimed, HasTarget, Reviewer, ParkedSubagent, Borrowed, HasRecoveryCopy, AutoResumeEligible bool }

// Ec2AutoResumeEligible is whether a session, as it was before its EC2 host
// was fenced, may resume on the replacement by itself. A parked top-level
// session follows the rule of a running one; a parked sub-agent is retired.
func Ec2AutoResumeEligible(session *SessionRecord, isSubagent bool) bool {
	open := session.State == SessionStateRunning || session.State == SessionStateDisconnected ||
		(session.State == SessionStateParked && !isSubagent)
	return open && session.PublishedMirrorAtMs != nil && len(session.AdditionalMounts) == 0
}

// Ec2FenceMemberDecision classifies a member without mutating it.
func Ec2FenceMemberDecision(i Ec2FenceMemberInput) Ec2FenceDecision {
	if i.Contested {
		return Ec2FenceSkipContestedGroup
	}
	if i.BusyLease {
		return Ec2FenceDeferBusyLease
	}
	if i.Reclaimed || !i.HasTarget {
		return Ec2FenceIgnoreAlreadyReclaimedOrNilTarget
	}
	if i.Reviewer {
		return Ec2FenceRetireToLostReviewer
	}
	if i.ParkedSubagent {
		return Ec2FenceRetireToLostParkedSuppressed
	}
	if i.Borrowed || !i.HasRecoveryCopy {
		return Ec2FenceRetireToLostNotifyParent
	}
	if i.AutoResumeEligible {
		return Ec2FenceRetireToErrorAutoResume
	}
	return Ec2FenceRetireToErrorManualOnly
}

// Ec2ResumeDecision identifies the action for an automatic resume.
type Ec2ResumeDecision int

const (
	Ec2ResumeSkip Ec2ResumeDecision = iota
	Ec2ResumeStart
	Ec2ResumePreserveAttachedTarget
)

// Ec2ResumeOriginInput contains the current session and destination facts.
type Ec2ResumeOriginInput struct {
	State                                                SessionState
	HasTarget                                            bool
	UpdatedAt, ExpectedUpdatedAt                         string
	PublishedMirrorAtMs                                  *int64
	OwnedCheckout                                        bool
	AdditionalMounts                                     int
	DestinationMatches, MirrorVerified, FailedAfterStart bool
}

// Ec2ResumeOriginDecision checks replacement resume eligibility and failure cleanup.
func Ec2ResumeOriginDecision(i Ec2ResumeOriginInput) Ec2ResumeDecision {
	if i.FailedAfterStart && i.HasTarget {
		return Ec2ResumePreserveAttachedTarget
	}
	if i.State == SessionStateError && !i.HasTarget && i.UpdatedAt == i.ExpectedUpdatedAt && i.PublishedMirrorAtMs != nil && i.OwnedCheckout && i.AdditionalMounts == 0 && i.DestinationMatches && i.MirrorVerified {
		return Ec2ResumeStart
	}
	return Ec2ResumeSkip
}

// Ec2CleanupDecision identifies the old-host cleanup action.
type Ec2CleanupDecision int

const (
	Ec2CleanupCompleteRemove Ec2CleanupDecision = iota
	Ec2CleanupCompleteRetainTombstone
	Ec2CleanupContinue
	Ec2CleanupResumeLater
	Ec2CleanupCompleteWithWarning
)

// Ec2CleanupInput contains cleanup progress, references, and an optional error.
type Ec2CleanupInput struct {
	OldRecordExists, AlreadyCleaned, AWSComplete, ActionableReferences, PreSwapAdmissions bool
	Err                                                                                   error
}

// Ec2CleanupAndTombstoneDecision preserves retryable cloud records and referenced tombstones.
func Ec2CleanupAndTombstoneDecision(i Ec2CleanupInput) Ec2CleanupDecision {
	if !i.OldRecordExists {
		return Ec2CleanupCompleteRemove
	}
	if i.AlreadyCleaned {
		if i.ActionableReferences || i.PreSwapAdmissions {
			return Ec2CleanupCompleteRetainTombstone
		}
		return Ec2CleanupCompleteRemove
	}
	if errors.Is(i.Err, context.Canceled) || errors.Is(i.Err, ErrOperationCancelled) {
		return Ec2CleanupResumeLater
	}
	if i.Err != nil {
		return Ec2CleanupCompleteWithWarning
	}
	if !i.AlreadyCleaned && !i.AWSComplete {
		return Ec2CleanupContinue
	}
	if i.ActionableReferences || i.PreSwapAdmissions {
		return Ec2CleanupCompleteRetainTombstone
	}
	return Ec2CleanupCompleteRemove
}

// Ec2CASAllowed checks the target, lineage, and phase of a replacement update.
func Ec2CASAllowed(current *Ec2HostReplacementRecord, targetName, replacementID string, expectedPhase Ec2HostReplacementPhase) bool {
	return current != nil && current.TargetName == targetName && current.ReplacementID == replacementID && current.Phase == expectedPhase
}

// Ec2AdmissionAllowed checks the selected destination against the owner and dead operations.
// Non-EC2 targets pass empty strings for both operation identities.
func Ec2AdmissionAllowed(selectedOpIdentity, ownerInstalledOpIdentity string, deadOps map[string]struct{}) bool {
	_, dead := deadOps[selectedOpIdentity]
	return selectedOpIdentity == ownerInstalledOpIdentity && !dead
}

// Ec2ChildFinishDeliveryInput contains observed and current child snapshots.
type Ec2ChildFinishDeliveryInput struct {
	ObservedState, CurrentState                                SessionState
	ObservedVersion, CurrentVersion                            string
	ParkedSuppressed, PendingAutoResumeMatch, AlreadyDelivered bool
}

// Ec2ShouldDeliverChildFinish rejects stale, suppressed, or already delivered terminal reports.
func Ec2ShouldDeliverChildFinish(i Ec2ChildFinishDeliveryInput) bool {
	return i.ObservedState == i.CurrentState && i.ObservedVersion == i.CurrentVersion && !i.AlreadyDelivered && !i.ParkedSuppressed && !(i.PendingAutoResumeMatch && i.CurrentState == SessionStateError)
}
