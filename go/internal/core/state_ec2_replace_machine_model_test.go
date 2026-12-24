package core

import (
	"context"
	"fmt"
	"iter"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
)

type ec2SwapModel struct {
	Config                                      int
	Published, Destroyed, Paused, Done, Crashed bool
	OldDestroyed, SameIP, Tombstone             bool
}

func (s ec2SwapModel) Clone() ec2SwapModel { return s }
func (s ec2SwapModel) Key() string {
	return fmt.Sprintf("%+v", s)
}

type ec2SwapActor struct {
	name   string
	mutant bool
}

func (a ec2SwapActor) Name() string { return a.name }
func (a ec2SwapActor) Moves(s ec2SwapModel) iter.Seq2[string, ec2SwapModel] {
	return func(yield func(string, ec2SwapModel) bool) {
		switch a.name {
		case "DaemonRunner":
			if s.Done || s.Paused {
				return
			}
			d := Ec2SwapDecision(Ec2SwapInput{MachineMatchesOld: s.Config == 0, TargetMatchesOld: s.Config == 0, MachineMatchesNew: s.Config == 1, TargetMatchesNew: s.Config == 1, HostReady: true})
			switch d {
			case Ec2SwapEffectProceed:
				s.Config = 1
				s.Published = true
				yield("publish config", s)
			case Ec2SwapEffectAlreadySwappedRollForward:
				s.Done = true
				yield("finish swap", s)
			case Ec2SwapEffectPauseForManualCleanup:
				if a.mutant {
					s.Destroyed = true
				} else {
					s.Paused = true
				}
				yield("handle mismatch", s)
			case Ec2SwapEffectCancelNewAttemptDestroyed:
				return
			}
		case "ManualCLI":
			if s.Published && !s.Done && !s.OldDestroyed {
				n := s
				n.OldDestroyed = true
				n.Tombstone = true
				yield("destroy old before cleanup", n)
			}
			if s.Published && s.Crashed && s.Config == 1 && !s.Done && !s.Paused {
				s.Config = 2
				yield("delete config", s)
			}
		case "CloudAWS":
			if s.OldDestroyed && !s.SameIP {
				n := s
				n.SameIP = true
				yield("reuse address", n)
			}
			if s.Paused && !s.Done {
				s.Done = true
				yield("settle pause", s)
			}
		case "SessionLifecycle":
			if s.Published && !s.Crashed && !s.Done {
				s.Crashed = true
				yield("crash runner", s)
			}
		}
	}
}
func ec2SwapSystem(mutant bool) *modelcheck.System[ec2SwapModel] {
	sys := modelcheck.New(ec2SwapModel{})
	for _, name := range []string{"DaemonRunner", "CloudAWS", "ManualCLI", "SessionLifecycle"} {
		sys.Actor(ec2SwapActor{name: name, mutant: mutant})
	}
	return sys.Invariant("never_destroy_published_vm", func(s ec2SwapModel) error {
		if s.Published && s.Destroyed {
			return fmt.Errorf("published instance destroyed")
		}
		return nil
	}).
		Reachable("ambiguous_swap_pause", func(s ec2SwapModel) bool { return s.Published && s.Paused }).
		Reachable("clean_swap", func(s ec2SwapModel) bool { return s.Done && s.Config == 1 }).
		Reachable("old_destroy_same_ip", func(s ec2SwapModel) bool { return s.OldDestroyed && s.SameIP && s.Tombstone }).
		Recoverable("settled", func(s ec2SwapModel) bool { return s.Done || s.Paused }, "DaemonRunner", "ManualCLI").
		Acyclic("daemon_progress", "DaemonRunner")
}
func TestEc2ReplaceMachineSwapModel(t *testing.T) {
	result := ec2SwapSystem(false).Explore(modelcheck.Options{Workers: 1})
	if len(result.Violations) != 0 || result.Truncated {
		t.Fatalf("model failed: %+v", result.Violations)
	}
	if _, ok := result.Witness("ambiguous_swap_pause"); !ok {
		t.Fatal("missing ambiguous swap witness")
	}
	t.Logf("explored %d states, %d edges; coverage: %v", result.States, result.Edges, result.Coverage)
}
func TestEc2ReplaceMachineMutantSwapMismatch(t *testing.T) {
	result := ec2SwapSystem(true).Explore(modelcheck.Options{Workers: 1, StopOnProperty: "never_destroy_published_vm"})
	if _, ok := result.Violation("never_destroy_published_vm"); !ok {
		t.Fatal("mutant survived")
	}
}

func TestEc2ReplaceMachineProvisionRecovery(t *testing.T) {
	op := "op"
	launching := Ec2AttemptLaunching
	preparing := Ec2AttemptPreparing
	refused := Ec2AttemptRefusedCleaning
	failed := Ec2AttemptFailedCleaning
	base := Ec2ProvisionStepInput{ReplacementID: "r", CurrentAttemptIndex: 0, PlacementCount: 2, CurrentAttemptOperation: &op, Disposition: &launching, AttemptExists: true}
	tests := []struct {
		name      string
		change    func(*Ec2ProvisionStepInput)
		effect    Ec2ProvisionEffect
		recovered string
		index     int
	}{
		{"empty instance inventory", func(i *Ec2ProvisionStepInput) { i.LaunchUncertain = true }, Ec2ProvisionPause, "", 0},
		{"persisted instance wins over empty inventory", func(i *Ec2ProvisionStepInput) { i.LaunchUncertain = true; i.InstanceID = "i-1" }, Ec2ProvisionRecoverInstance, "i-1", 0},
		{"tagged instance", func(i *Ec2ProvisionStepInput) { i.LaunchUncertain = true; i.InventoryInstanceID = "i-1" }, Ec2ProvisionRecoverInstance, "i-1", 0},
		{"empty EIP inventory", func(i *Ec2ProvisionStepInput) { i.EipAllocationPending = true }, Ec2ProvisionPause, "", 0},
		{"persisted EIP", func(i *Ec2ProvisionStepInput) { i.EipAllocationPending = true; i.EipAllocationID = "e-1" }, Ec2ProvisionRecoverEIP, "e-1", 0},
		{"tagged EIP", func(i *Ec2ProvisionStepInput) { i.EipAllocationPending = true; i.InventoryEipAllocationID = "e-1" }, Ec2ProvisionRecoverEIP, "e-1", 0},
		{"missing linked preparing", func(i *Ec2ProvisionStepInput) { i.Disposition = &preparing; i.AttemptExists = false }, Ec2ProvisionPause, "", 0},
		{"refusal first records disposition", func(i *Ec2ProvisionStepInput) { i.PlacementRefused = true }, Ec2ProvisionMarkRefusedCleaning, "", 0},
		{"refusal waits for cleanup", func(i *Ec2ProvisionStepInput) { i.Disposition = &refused }, Ec2ProvisionCleanAttempt, "", 0},
		{"refusal advances after cleanup", func(i *Ec2ProvisionStepInput) { i.Disposition = &refused; i.CleanupSettled = true }, Ec2ProvisionAdvancePlacement, "", 1},
		{"standby failure advances after cleanup", func(i *Ec2ProvisionStepInput) {
			i.InstanceID = "i-1"
			i.Preprovisioning = true
			i.DeterministicFailure = true
		}, Ec2ProvisionMarkRefusedCleaning, "", 0},
		{"post launch failure records disposition", func(i *Ec2ProvisionStepInput) { i.InstanceID = "i-1"; i.DeterministicFailure = true }, Ec2ProvisionMarkFailedCleaning, "", 0},
		{"failure waits for cleanup", func(i *Ec2ProvisionStepInput) { i.Disposition = &failed }, Ec2ProvisionCleanAttempt, "", 0},
		{"failure after cleanup", func(i *Ec2ProvisionStepInput) { i.Disposition = &failed; i.CleanupSettled = true }, Ec2ProvisionFail, "", 0},
		{"unknown cloud reply", func(i *Ec2ProvisionStepInput) { i.AmbiguousFailure = true }, Ec2ProvisionPause, "", 0},
		{"auth failure", func(i *Ec2ProvisionStepInput) { i.AuthFailed = true }, Ec2ProvisionPause, "", 0},
		{"wrong account", func(i *Ec2ProvisionStepInput) { i.AccountMismatch = true }, Ec2ProvisionPause, "", 0},
		{"manual destroy", func(i *Ec2ProvisionStepInput) { i.DestroyRequested = true }, Ec2ProvisionCancel, "", 0},
		{"config changed", func(i *Ec2ProvisionStepInput) { i.ConfigChanged = true }, Ec2ProvisionCancel, "", 0},
		{"supervisor cancelled", func(i *Ec2ProvisionStepInput) { i.Cancelled = true }, Ec2ProvisionWait, "", 0},
		{"ready", func(i *Ec2ProvisionStepInput) { i.HostReady = true }, Ec2ProvisionReady, "", 0},
		{"preparing before launch", func(i *Ec2ProvisionStepInput) { i.Disposition = &preparing }, Ec2ProvisionMarkLaunching, "", 0},
		{"placement exhausted", func(i *Ec2ProvisionStepInput) { i.CurrentAttemptOperation = nil; i.CurrentAttemptIndex = 2 }, Ec2ProvisionFail, "", 2},
		{"link fresh inert record", func(i *Ec2ProvisionStepInput) {
			i.CurrentAttemptOperation = nil
			i.PreparedOperation = "fresh"
			i.PreparedInert = true
			i.PreparedJobID = "r:0"
		}, Ec2ProvisionLinkPreparing, "", 0},
		{"sweep orphan after crash", func(i *Ec2ProvisionStepInput) {
			i.CurrentAttemptOperation = nil
			i.OrphanPreparing = true
			i.OrphanInert = true
			i.OrphanJobID = "r:0"
		}, Ec2ProvisionSweepAndPrepare, "", 0},
		{"do not sweep non-inert record", func(i *Ec2ProvisionStepInput) {
			i.CurrentAttemptOperation = nil
			i.OrphanPreparing = true
			i.OrphanJobID = "r:0"
		}, Ec2ProvisionPause, "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			i := base
			tc.change(&i)
			d := Ec2ProvisionStepDecision(i)
			if d.Effect != tc.effect || d.RecoveredID != tc.recovered || d.NextAttemptIndex != tc.index {
				t.Fatalf("decision %+v", d)
			}
		})
	}
}

func TestEc2ReplaceMachineLifecycleGuards(t *testing.T) {
	mirror := int64(1)
	valid := Ec2ResumeOriginInput{State: SessionStateError, UpdatedAt: "v", ExpectedUpdatedAt: "v", PublishedMirrorAtMs: &mirror, OwnedCheckout: true, DestinationMatches: true, MirrorVerified: true}
	variants := []struct {
		name   string
		change func(*Ec2ResumeOriginInput)
	}{
		{"state", func(i *Ec2ResumeOriginInput) { i.State = SessionStateRunning }}, {"target", func(i *Ec2ResumeOriginInput) { i.HasTarget = true }}, {"version", func(i *Ec2ResumeOriginInput) { i.UpdatedAt = "new" }}, {"mirror publication", func(i *Ec2ResumeOriginInput) { i.PublishedMirrorAtMs = nil }}, {"checkout", func(i *Ec2ResumeOriginInput) { i.OwnedCheckout = false }}, {"mounts", func(i *Ec2ResumeOriginInput) { i.AdditionalMounts = 1 }}, {"destination", func(i *Ec2ResumeOriginInput) { i.DestinationMatches = false }}, {"mirror verification", func(i *Ec2ResumeOriginInput) { i.MirrorVerified = false }},
	}
	if Ec2ResumeOriginDecision(valid) != Ec2ResumeStart {
		t.Fatal("eligible resume refused")
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			i := valid
			v.change(&i)
			if Ec2ResumeOriginDecision(i) != Ec2ResumeSkip {
				t.Fatal("ineligible resume accepted")
			}
		})
	}
	valid.HasTarget = true
	valid.FailedAfterStart = true
	if Ec2ResumeOriginDecision(valid) != Ec2ResumePreserveAttachedTarget {
		t.Fatal("post-start target discarded")
	}
	if Ec2ShouldDeliverChildFinish(Ec2ChildFinishDeliveryInput{ObservedState: SessionStateError, CurrentState: SessionStateRunning, ObservedVersion: "1", CurrentVersion: "2"}) {
		t.Fatal("stale terminal report accepted")
	}
	if Ec2ShouldDeliverChildFinish(Ec2ChildFinishDeliveryInput{ObservedState: SessionStateError, CurrentState: SessionStateError, ObservedVersion: "1", CurrentVersion: "1", PendingAutoResumeMatch: true}) {
		t.Fatal("pending resume reported")
	}
	for _, state := range []SessionState{SessionStateParked, SessionStateRunning} {
		if !Ec2ShouldDeliverChildFinish(Ec2ChildFinishDeliveryInput{ObservedState: state, CurrentState: state, ObservedVersion: "v", CurrentVersion: "v"}) {
			t.Fatalf("matching %s report rejected", state)
		}
	}
	if Ec2ShouldDeliverChildFinish(Ec2ChildFinishDeliveryInput{ObservedState: SessionStateParked, CurrentState: SessionStateLost, ObservedVersion: "v", CurrentVersion: "v", ParkedSuppressed: true}) {
		t.Fatal("stale parked report delivered")
	}

}

func TestEc2ReplaceMachineCleanupAndLineage(t *testing.T) {
	for _, err := range []error{context.Canceled, ErrOperationCancelled} {
		if got := Ec2CleanupAndTombstoneDecision(Ec2CleanupInput{OldRecordExists: true, Err: fmt.Errorf("wrapped: %w", err)}); got != Ec2CleanupResumeLater {
			t.Fatalf("cancel: %v", got)
		}
	}
	if got := Ec2CleanupAndTombstoneDecision(Ec2CleanupInput{Err: fmt.Errorf("STS denied")}); got != Ec2CleanupCompleteRemove {
		t.Fatalf("missing old record must precede STS: %v", got)
	}
	if got := Ec2CleanupAndTombstoneDecision(Ec2CleanupInput{OldRecordExists: true, Err: fmt.Errorf("partial cleanup")}); got != Ec2CleanupCompleteWithWarning {
		t.Fatalf("cleanup error: %v", got)
	}
	for _, i := range []Ec2CleanupInput{{OldRecordExists: true, AWSComplete: true, ActionableReferences: true}, {OldRecordExists: true, AlreadyCleaned: true, PreSwapAdmissions: true}} {
		if Ec2CleanupAndTombstoneDecision(i) != Ec2CleanupCompleteRetainTombstone {
			t.Fatal("referenced tombstone removed")
		}
	}
	next := "new"
	prev := Ec2HostReplacementRecord{OldOperation: "old", Phase: Ec2ReplacementPhaseCompleted, CompletedNewOperation: &next, ReapTimestamps: []string{"2026-12-12T00:00:00Z", "2026-12-12T00:10:00Z"}}
	claim := Ec2ClaimLineageDecision(&prev, "new", "next", "2026-12-12T00:20:00Z")
	if !claim.Allowed || len(claim.ReapTimestamps) != 2 {
		t.Fatal("completed lineage lost")
	}
	if cap, _ := Ec2SpendCapDecision(claim.ReapTimestamps, "2026-12-12T00:20:00Z"); !cap {
		t.Fatal("third reap not capped")
	}
	if cap, ts := Ec2SpendCapDecision(claim.ReapTimestamps, "2026-12-12T01:10:01Z"); cap || len(ts) != 1 {
		t.Fatalf("expired timestamps not pruned: %v %v", cap, ts)
	}
	if Ec2ClaimLineageDecision(&prev, "old", "again", "now").Allowed {
		t.Fatal("same operation claimed twice")
	}
	if other := Ec2ClaimLineageDecision(&prev, "unrelated", "other", "now"); !other.Allowed || len(other.ReapTimestamps) != 0 {
		t.Fatal("unrelated host inherited lineage")
	}
}

// ec2ProvisionModel keeps durable state separate from cloud resources and
// runner-local progress. A crash clears only the latter.
type ec2ProvisionModel struct {
	Step, Index, VMs, EIPs                                                                                                                                                                                                                    int
	File, Linked, CrashUsed, OrphanSwept, Destroy, Uncertain, EIPPending, Paused, Done, Refusal, Cleaned, InstanceKnown, EIPKnown, LaunchAfterDestroy, PostFailure, RowNew, Corrupted, Reordered, InstanceVisible, EIPVisible, EmptyInventory bool
	Disposition                                                                                                                                                                                                                               Ec2AttemptDisposition
}

func (s ec2ProvisionModel) Clone() ec2ProvisionModel { return s }
func (s ec2ProvisionModel) Key() string              { return fmt.Sprintf("%+v", s) }

type ec2ProvisionActor struct{ name, mutant string }

func (a ec2ProvisionActor) Name() string { return a.name }
func (a ec2ProvisionActor) Moves(s ec2ProvisionModel) iter.Seq2[string, ec2ProvisionModel] {
	return func(yield func(string, ec2ProvisionModel) bool) {
		switch a.name {
		case "DaemonRunner":
			if s.Paused || s.Done {
				return
			}
			op := "op"
			var linked *string
			var disposition *Ec2AttemptDisposition
			if s.Linked {
				linked = &op
				disposition = &s.Disposition
			}
			i := Ec2ProvisionStepInput{ReplacementID: "r", CurrentAttemptIndex: s.Index, PlacementCount: 2, CurrentAttemptOperation: linked, Disposition: disposition, AttemptExists: s.File, DestroyRequested: s.Destroy, LaunchUncertain: s.Uncertain, EipAllocationPending: s.EIPPending, PlacementRefused: s.Refusal, CleanupSettled: s.Cleaned, DeterministicFailure: s.PostFailure}
			if s.InstanceVisible {
				i.InventoryInstanceID = "i"
			}
			if s.EIPVisible {
				i.InventoryEipAllocationID = "e"
			}
			if s.InstanceKnown {
				i.InstanceID = "i"
			}
			if s.EIPKnown {
				i.EipAllocationID = "e"
			}
			if s.Step == 1 && s.File {
				i.PreparedOperation = "op"
				i.PreparedInert = true
				i.PreparedJobID = fmt.Sprintf("r:%d", s.Index)
			}
			if s.Step == 0 && s.File {
				i.OrphanPreparing = true
				i.OrphanInert = true
				i.OrphanJobID = fmt.Sprintf("r:%d", s.Index)
			}
			d := Ec2ProvisionStepDecision(i)
			if a.mutant == "ignore_destroy" || a.mutant == "ignore_eip" || a.mutant == "ignore_disposition" || a.mutant == "uncertain_rotation" {
				d = ec2MutatedProvisionDecision(i, a.mutant)
			}
			switch {
			case d.Effect == Ec2ProvisionCancel:
				s.Paused = true
				yield("cancel operation", s)
			case s.Step == 0 && d.Effect == Ec2ProvisionSweepAndPrepare:
				if s.File {
					s.OrphanSwept = true
				}
				s.File = true
				s.Step = 1
				yield("write inert record", s)
			case s.Step == 1 && d.Effect == Ec2ProvisionLinkPreparing:
				row := Ec2HostReplacementRecord{TargetName: "target", ReplacementID: "r", Phase: Ec2ReplacementPhaseProvisioning}
				if s.RowNew {
					row.ReplacementID = "new"
				}
				allowed := Ec2CASAllowed(&row, "target", "r", Ec2ReplacementPhaseProvisioning)
				if a.mutant == "omit_cas_id" {
					allowed = row.TargetName == "target" && row.Phase == Ec2ReplacementPhaseProvisioning
				}
				if allowed {
					if s.RowNew {
						s.Corrupted = true
					}
					s.Linked = true
					s.Disposition = Ec2AttemptPreparing
					s.Step = 2
					yield("link record", s)
				} else {
					s.Paused = true
					yield("abandon stale runner", s)
				}
			case s.Step == 2 && d.Effect == Ec2ProvisionMarkLaunching:
				s.Disposition = Ec2AttemptLaunching
				s.Step = 3
				yield("mark launching", s)
			case s.Step == 7:
				s.Paused = true
				yield("pause unacknowledged request", s)
			case s.Step == 3 && d.Effect == Ec2ProvisionLaunchOrContinue:
				s.Step = 7
				if s.Destroy {
					s.LaunchAfterDestroy = true
				}
				yield("admit launch", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionRecoverInstance:
				s.Uncertain = false
				s.InstanceKnown = true
				yield("persist discovered instance", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionPause:
				s.EmptyInventory = true
				s.Paused = true
				yield("pause uncertainty", s)
			case s.Step == 4 && s.Uncertain && s.Index == 0 && d.Effect == Ec2ProvisionLaunchOrContinue:
				s.Index++
				s.Step = 7
				yield("rotate placement", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionMarkFailedCleaning:
				s.Disposition = Ec2AttemptFailedCleaning
				s.PostFailure = false
				yield("mark failed cleanup", s)
			case s.Step == 4 && s.Disposition == Ec2AttemptFailedCleaning && d.Effect == Ec2ProvisionCleanAttempt:
				s.VMs = 0
				s.Cleaned = true
				yield("cleanup failed instance", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionFail:
				s.Paused = true
				yield("settle failed attempt", s)
			case s.Step == 4 && s.Disposition == Ec2AttemptFailedCleaning && d.Effect == Ec2ProvisionLaunchOrContinue:
				s.Step = 7
				yield("relaunch failed attempt", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionMarkRefusedCleaning:
				s.Disposition = Ec2AttemptRefusedCleaning
				yield("mark refusal", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionCleanAttempt:
				s.Cleaned = true
				yield("clean refused attempt", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionAdvancePlacement:
				s.Index++
				s.Step = 0
				s.Linked = false
				s.File = false
				s.Refusal = false
				s.Cleaned = false
				yield("advance placement", s)
			case s.Step == 4 && d.Effect == Ec2ProvisionLaunchOrContinue && s.InstanceKnown:
				s.Step = 5
				yield("continue to address", s)
			case s.Step == 6 && d.Effect == Ec2ProvisionRecoverEIP:
				s.EIPPending = false
				s.EIPKnown = true
				yield("persist discovered address", s)
			case s.Step == 6 && d.Effect == Ec2ProvisionPause:
				s.EmptyInventory = true
				s.Paused = true
				yield("pause address uncertainty", s)
			case s.Step == 6 && d.Effect == Ec2ProvisionLaunchOrContinue && s.EIPPending:
				s.EIPs++
				s.Paused = true
				yield("allocate duplicate address", s)
			case s.Step == 6 && d.Effect == Ec2ProvisionLaunchOrContinue && s.EIPKnown:
				s.Done = true
				yield("publish ready", s)
			}
		case "CloudAWS":
			if s.Done || s.Paused {
				return
			}
			if s.CrashUsed && !s.Reordered {
				n := s
				n.Reordered = true
				yield("reorder zones", n)
			}
			if s.Uncertain && s.VMs == 0 {
				n := s
				n.VMs = 1
				yield("materialize instance later", n)
			}
			if s.Uncertain && s.VMs > 0 && !s.InstanceVisible {
				n := s
				n.InstanceVisible = true
				yield("discover tagged instance", n)
			}
			if s.EIPPending && s.EIPs == 0 {
				n := s
				n.EIPs = 1
				yield("materialize address later", n)
			}
			if s.EIPPending && s.EIPs > 0 && !s.EIPVisible {
				n := s
				n.EIPVisible = true
				yield("discover tagged address", n)
			}
			if s.Step == 7 {
				if s.Index == 0 {
					n := s
					n.Refusal = true
					n.Step = 4
					yield("refuse first zone", n)
				}
				n := s
				n.VMs++
				n.InstanceKnown = true
				n.PostFailure = true
				n.Step = 4
				yield("fail postlaunch verification", n)
				n = s
				n.VMs++
				n.InstanceKnown = true
				n.Step = 4
				yield("launch instance", n)
				n = s
				n.VMs++
				n.Uncertain = true
				n.Step = 4
				yield("lose launch reply", n)
				n = s
				n.Uncertain = true
				n.Step = 4
				yield("lose launch before materialization", n)
			}
			if s.Step == 5 {
				n := s
				n.EIPs++
				n.EIPKnown = true
				n.Step = 6
				yield("allocate address", n)
				n = s
				n.EIPs++
				n.EIPPending = true
				n.Step = 6
				yield("lose address reply", n)
				n = s
				n.EIPPending = true
				n.Step = 6
				yield("lose address before materialization", n)
			}
		case "ManualCLI":
			if s.Step == 1 && !s.RowNew {
				n := s
				n.RowNew = true
				yield("replace lineage", n)
			}
			if !s.Done && !s.Paused && !s.Destroy && s.Step != 7 {
				n := s
				n.Destroy = true
				yield("request destroy", n)
			}
			if s.Paused && (s.VMs > 0 || s.EIPs > 0 || s.File) {
				s.VMs = 0
				s.EIPs = 0
				s.File = false
				yield("destroy retained attempt", s)
			}
		case "SessionLifecycle":
			if !s.CrashUsed && s.Step == 1 {
				s.CrashUsed = true
				s.Step = 0
				yield("crash before linking", s)
			}
		}
	}
}
func ec2ProvisionSystem(mutant string) *modelcheck.System[ec2ProvisionModel] {
	sys := modelcheck.New(ec2ProvisionModel{})
	for _, name := range []string{"DaemonRunner", "CloudAWS", "ManualCLI", "SessionLifecycle"} {
		sys.Actor(ec2ProvisionActor{name: name, mutant: mutant})
	}
	return sys.Invariant("at_most_one_paid_replacement_vm", func(s ec2ProvisionModel) error {
		if s.VMs > 1 {
			return fmt.Errorf("%d instances", s.VMs)
		}
		return nil
	}).
		Invariant("no_stale_runner_corruption", func(s ec2ProvisionModel) error {
			if s.Corrupted {
				return fmt.Errorf("stale runner changed replacement")
			}
			return nil
		}).
		Invariant("no_launch_after_destroy", func(s ec2ProvisionModel) error {
			if s.LaunchAfterDestroy {
				return fmt.Errorf("launched after destroy")
			}
			return nil
		}).
		Invariant("no_double_allocated_eip", func(s ec2ProvisionModel) error {
			if s.EIPs > 1 {
				return fmt.Errorf("%d addresses", s.EIPs)
			}
			return nil
		}).
		Recoverable("recoverable", func(s ec2ProvisionModel) bool { return s.Done || (s.Paused && s.VMs == 0 && s.EIPs == 0 && !s.File) }, "DaemonRunner", "ManualCLI").
		Acyclic("daemon_progress", "DaemonRunner").
		Reachable("clean_launch", func(s ec2ProvisionModel) bool { return s.Done && s.Index == 1 }).
		Reachable("uncertain_launch", func(s ec2ProvisionModel) bool { return s.Paused && s.Uncertain && s.VMs == 1 }).
		Reachable("uncertain_eip", func(s ec2ProvisionModel) bool { return s.Paused && s.EIPPending && s.EIPs == 1 }).
		Reachable("reordered_restart", func(s ec2ProvisionModel) bool { return s.CrashUsed && s.Reordered && s.OrphanSwept }).
		Reachable("first_inventory_empty", func(s ec2ProvisionModel) bool { return s.EmptyInventory && s.Paused }).
		Reachable("orphan_swept", func(s ec2ProvisionModel) bool { return s.OrphanSwept })
}
func TestEc2ReplaceMachineProvisionModel(t *testing.T) {
	r := ec2ProvisionSystem("").Explore(modelcheck.Options{Workers: 1})
	if r.Truncated || len(r.Violations) > 0 {
		t.Fatalf("%+v", r.Violations)
	}
	t.Logf("%d states %d edges; %v", r.States, r.Edges, r.Coverage)
}

type ec2FenceModel struct {
	Step, Version, Candidate, ObservedVersion                                                                                                                                                                          int
	Target, Crashed, Contested, Snapshot, Running, Pending, Delivered, LiveTargetLost, FailedStart, ManualSuspend, Relapsed, Group2Target, Group2Fenced, Closing, Parked, ParkedLost, ParkedSuppressed, ParkedReported bool
}

func (s ec2FenceModel) Clone() ec2FenceModel { return s }
func (s ec2FenceModel) Key() string          { return fmt.Sprintf("%+v", s) }

type ec2FenceActor struct{ name, mutant string }

func (a ec2FenceActor) Name() string { return a.name }
func (a ec2FenceActor) Moves(s ec2FenceModel) iter.Seq2[string, ec2FenceModel] {
	return func(yield func(string, ec2FenceModel) bool) {
		switch a.name {
		case "DaemonRunner":
			switch s.Step {
			case 0:
				d := Ec2FenceMemberDecision(Ec2FenceMemberInput{HasTarget: true, HasRecoveryCopy: true, AutoResumeEligible: true})
				if d == Ec2FenceRetireToErrorAutoResume {
					s.Target = false
					s.Version++
					s.Candidate = s.Version
					s.Pending = true
					s.Step = 1
					yield("fence group one", s)
				}
			case 1:
				d := Ec2FenceMemberDecision(Ec2FenceMemberInput{HasTarget: s.Target, HasRecoveryCopy: true, AutoResumeEligible: true})
				if a.mutant == "refence_nil" && !s.Target {
					d = ec2FenceWithoutNilGuard(Ec2FenceMemberInput{HasTarget: s.Target, HasRecoveryCopy: true, AutoResumeEligible: true})
				}
				if d == Ec2FenceRetireToErrorAutoResume {
					s.Version++
					s.Candidate = s.Version
				}
				s.Step = 2
				yield("replay group one", s)
			case 2:
				d := Ec2FenceMemberDecision(Ec2FenceMemberInput{Contested: s.Contested || s.Closing, HasTarget: s.Group2Target, HasRecoveryCopy: true, AutoResumeEligible: true})
				if d == Ec2FenceRetireToErrorAutoResume {
					s.Group2Target = false
					s.Group2Fenced = true
				}
				s.Step = 3
				yield("settle group two", s)
			case 3:
				v := fmt.Sprint(s.Version)
				expected := fmt.Sprint(s.Candidate)
				mirror := int64(1)
				state := SessionStateError
				if s.ManualSuspend {
					state = SessionStateStopped
				}
				d := Ec2ResumeOriginDecision(Ec2ResumeOriginInput{State: state, HasTarget: s.Target, UpdatedAt: v, ExpectedUpdatedAt: expected, PublishedMirrorAtMs: &mirror, OwnedCheckout: true, DestinationMatches: true, MirrorVerified: true})
				if d == Ec2ResumeStart {
					s.Running = true
					s.Target = true
					s.Version++
				}
				s.Pending = false
				s.Step = 4
				yield("resume candidate", s)
			case 4:
				if s.Parked && !s.ParkedLost {
					d := Ec2FenceMemberDecision(Ec2FenceMemberInput{HasTarget: true, ParkedSubagent: true})
					if d == Ec2FenceRetireToLostParkedSuppressed {
						n := s
						n.ParkedLost = true
						n.ParkedSuppressed = true
						yield("fence parked child", n)
					}
				}
				if s.FailedStart {
					d := Ec2ResumeOriginDecision(Ec2ResumeOriginInput{FailedAfterStart: true, HasTarget: s.Target})
					if a.mutant == "clear_attached" {
						d = ec2ResumeWithoutPreserve(Ec2ResumeOriginInput{FailedAfterStart: true, HasTarget: s.Target})
					}
					if d != Ec2ResumePreserveAttachedTarget {
						s.Target = false
						s.LiveTargetLost = true
					}
					s.FailedStart = false
					yield("settle uncertain start", s)
				}
			}
		case "SessionLifecycle":
			if s.Step == 1 && !s.Crashed {
				n := s
				n.Crashed = true
				yield("crash after group one", n)
			}
			if s.Step < 2 && !s.Contested {
				n := s
				n.Contested = true
				yield("start move", n)
			}
			if s.Step < 2 && !s.Closing {
				n := s
				n.Closing = true
				yield("start close", n)
			}
			if s.Step <= 4 && !s.Parked {
				n := s
				n.Parked = true
				yield("park child", n)
			}
			if s.ParkedLost && !s.ParkedReported {
				i := Ec2ChildFinishDeliveryInput{ObservedState: SessionStateLost, CurrentState: SessionStateLost, ObservedVersion: "1", CurrentVersion: "1", ParkedSuppressed: s.ParkedSuppressed}
				if Ec2ShouldDeliverChildFinish(i) {
					n := s
					n.ParkedReported = true
					yield("report parked child", n)
				}
			}
			if s.Step >= 1 && s.Step <= 3 && !s.Snapshot {
				n := s
				n.Snapshot = true
				n.ObservedVersion = s.Version
				yield("capture child error", n)
			}
			if s.Step >= 1 && s.Step <= 3 && !s.ManualSuspend {
				n := s
				n.ManualSuspend = true
				n.Version++
				yield("suspend candidate", n)
			}
			if s.Running && !s.Relapsed && !s.FailedStart {
				n := s
				n.Running = false
				n.Relapsed = true
				n.Version++
				yield("child errors again", n)
			}
			if s.Running && s.Step == 4 && !s.FailedStart && s.Target {
				n := s
				n.FailedStart = true
				yield("lose start acknowledgement", n)
			}
			if s.Snapshot && !s.Delivered {
				current := SessionStateError
				if s.Running {
					current = SessionStateRunning
				}
				if s.ManualSuspend {
					current = SessionStateStopped
				}
				i := Ec2ChildFinishDeliveryInput{ObservedState: SessionStateError, CurrentState: current, ObservedVersion: fmt.Sprint(s.ObservedVersion), CurrentVersion: fmt.Sprint(s.Version), PendingAutoResumeMatch: s.Pending}
				deliver := Ec2ShouldDeliverChildFinish(i)
				if a.mutant == "stale_report" {
					deliver = ec2FinishWithoutVersion(i)
				}
				if deliver {
					s.Delivered = true
					yield("deliver finish", s)
				}
			}
		}
	}
}
func ec2FenceSystem(mutant string) *modelcheck.System[ec2FenceModel] {
	sys := modelcheck.New(ec2FenceModel{Target: true, Group2Target: true})
	sys.Actor(ec2FenceActor{name: "DaemonRunner", mutant: mutant}).Actor(ec2FenceActor{name: "SessionLifecycle", mutant: mutant})
	return sys.Invariant("fencing_replay_preserves_candidate_version", func(s ec2FenceModel) error {
		if s.Candidate > 1 {
			return fmt.Errorf("candidate version %d", s.Candidate)
		}
		return nil
	}).
		Invariant("no_premature_or_duplicate_child_report", func(s ec2FenceModel) error {
			if s.ParkedReported || (s.Delivered && (s.ObservedVersion != s.Version || s.Running || s.Pending)) {
				return fmt.Errorf("stale report")
			}
			return nil
		}).
		Invariant("no_lost_live_target_after_uncertain_resume", func(s ec2FenceModel) error {
			if s.LiveTargetLost {
				return fmt.Errorf("lost attached target")
			}
			return nil
		}).
		Recoverable("settled", func(s ec2FenceModel) bool { return s.Step == 4 && !s.FailedStart }, "DaemonRunner").Acyclic("daemon_progress", "DaemonRunner").
		Reachable("parked_suppressed", func(s ec2FenceModel) bool { return s.ParkedLost && s.ParkedSuppressed }).
		Reachable("crash_replay", func(s ec2FenceModel) bool { return s.Crashed && s.Step >= 2 }).
		Reachable("resume_after_snapshot", func(s ec2FenceModel) bool { return s.Snapshot && s.Running }).
		Reachable("uncertain_resume", func(s ec2FenceModel) bool { return s.FailedStart && s.Target })
}
func TestEc2ReplaceMachineFenceModel(t *testing.T) {
	r := ec2FenceSystem("").Explore(modelcheck.Options{Workers: 1})
	if r.Truncated || len(r.Violations) > 0 {
		t.Fatalf("%+v", r.Violations)
	}
	t.Logf("%d states %d edges", r.States, r.Edges)
}

func TestEc2ReplaceMachineProvisionMutants(t *testing.T) {
	for _, tc := range []struct{ mutant, property string }{{"uncertain_rotation", "at_most_one_paid_replacement_vm"}, {"ignore_eip", "no_double_allocated_eip"}, {"ignore_destroy", "no_launch_after_destroy"}, {"ignore_disposition", "at_most_one_paid_replacement_vm"}, {"omit_cas_id", "no_stale_runner_corruption"}} {
		t.Run(tc.mutant, func(t *testing.T) {
			r := ec2ProvisionSystem(tc.mutant).Explore(modelcheck.Options{Workers: 1, StopOnProperty: tc.property})
			if _, ok := r.Violation(tc.property); !ok {
				t.Fatal("mutant survived")
			}
		})
	}
}
func TestEc2ReplaceMachineFenceMutants(t *testing.T) {
	for _, tc := range []struct{ mutant, property string }{{"refence_nil", "fencing_replay_preserves_candidate_version"}, {"clear_attached", "no_lost_live_target_after_uncertain_resume"}, {"stale_report", "no_premature_or_duplicate_child_report"}} {
		t.Run(tc.mutant, func(t *testing.T) {
			r := ec2FenceSystem(tc.mutant).Explore(modelcheck.Options{Workers: 1, StopOnProperty: tc.property})
			if _, ok := r.Violation(tc.property); !ok {
				t.Fatal("mutant survived")
			}
		})
	}
}

type ec2CleanupModel struct {
	Phase                                                                                                                                                                              int
	Machine, Template                                                                                                                                                                  int
	Published, Reloaded, DeadBlocked, OldDestroyed, Tombstone, Reference, Reservation, SameIP, AWSFailure, Warning, Lineage, Paused, DestroyedNew, Admission, SSH, Fenced, SpendPaused bool
}

func (s ec2CleanupModel) Clone() ec2CleanupModel { return s }
func (s ec2CleanupModel) Key() string            { return fmt.Sprintf("%+v", s) }

type ec2CleanupActor struct{ name, mutant string }

func (a ec2CleanupActor) Name() string { return a.name }
func (a ec2CleanupActor) Moves(s ec2CleanupModel) iter.Seq2[string, ec2CleanupModel] {
	return func(yield func(string, ec2CleanupModel) bool) {
		switch a.name {
		case "DaemonRunner":
			switch s.Phase {
			case 0:
				effect := Ec2SwapDecision(Ec2SwapInput{MachineMatchesOld: s.Machine == 0, TargetMatchesOld: s.Template == 0, MachineMatchesNew: s.Machine == 1, TargetMatchesNew: s.Template == 1, HostReady: true})
				switch effect {
				case Ec2SwapEffectProceed:
					s.Machine = 1
					s.Template = 1
					s.Published = true
					s.Phase = 1
					yield("publish config", s)
				case Ec2SwapEffectAlreadySwappedRollForward:
					s.Phase = 1
					yield("recover published swap", s)
				case Ec2SwapEffectPauseForManualCleanup:
					if a.mutant == "clean_mismatch" {
						s.DestroyedNew = true
					} else {
						s.Paused = true
					}
					s.Phase = 3
					yield("handle mismatch", s)
				case Ec2SwapEffectCancelNewAttemptDestroyed:
					return
				}
			case 1:
				s.Reloaded = true
				s.DeadBlocked = false
				s.Phase = 2
				yield("reload controller", s)
			case 2:
				var err error
				if s.AWSFailure {
					err = fmt.Errorf("STS denied")
				}
				d := Ec2CleanupAndTombstoneDecision(Ec2CleanupInput{OldRecordExists: true, AlreadyCleaned: s.OldDestroyed, AWSComplete: !s.AWSFailure, ActionableReferences: s.Reference, PreSwapAdmissions: s.Reservation, Err: err})
				switch d {
				case Ec2CleanupCompleteWithWarning:
					s.Warning = true
					next := "new"
					prev := Ec2HostReplacementRecord{OldOperation: "old", Phase: Ec2ReplacementPhaseCompleted, CompletedNewOperation: &next, ReapTimestamps: []string{"2026-12-12T00:01:00Z", "2026-12-12T00:02:00Z"}}
					claim := Ec2ClaimLineageDecision(&prev, "new", "r2", "2026-12-12T00:03:00Z")
					cap, _ := Ec2SpendCapDecision(claim.ReapTimestamps, "2026-12-12T00:03:00Z")
					s.Lineage = claim.Allowed && cap
					s.Phase = 3
					yield("complete with warning", s)
				case Ec2CleanupCompleteRetainTombstone:
					s.Tombstone = true
					s.Lineage = true
					s.Phase = 3
					yield("complete with tombstone", s)
				case Ec2CleanupCompleteRemove:
					s.Tombstone = false
					s.Lineage = true
					s.Phase = 3
					yield("complete cleanup", s)
				case Ec2CleanupContinue, Ec2CleanupResumeLater:
					return
				}
			case 3:
				if s.Lineage && !s.Fenced {
					n := s
					n.Fenced = true
					yield("fence next interruption", n)
				}
				if s.Fenced && !s.SpendPaused {
					next := "new"
					prev := Ec2HostReplacementRecord{OldOperation: "old", Phase: Ec2ReplacementPhaseCompleted, CompletedNewOperation: &next, ReapTimestamps: []string{"2026-12-12T00:01:00Z", "2026-12-12T00:02:00Z"}}
					c := Ec2ClaimLineageDecision(&prev, "new", "r2", "2026-12-12T00:03:00Z")
					exceed, _ := Ec2SpendCapDecision(c.ReapTimestamps, "2026-12-12T00:03:00Z")
					if exceed {
						n := s
						n.SpendPaused = true
						yield("pause third reap", n)
					}
				}
				if s.Tombstone && !s.Reference && !s.Reservation {
					s.Tombstone = false
					s.Phase = 4
					yield("sweep tombstone", s)
				}
			}
		case "CloudAWS":
			if s.Published && !s.SameIP {
				n := s
				n.SameIP = true
				yield("reuse address", n)
			}
			if s.Phase == 1 && !s.AWSFailure && !s.OldDestroyed {
				n := s
				n.AWSFailure = true
				yield("fail auth", n)
			}
		case "ManualCLI":
			if s.Published && s.Phase == 1 && !s.OldDestroyed {
				n := s
				n.OldDestroyed = true
				n.Tombstone = true
				if a.mutant == "drop_tombstone" {
					n.Tombstone = false
				}
				yield("destroy old operation", n)
			}
			if s.Published && s.Phase == 1 && s.Machine == 1 && s.Template == 1 {
				n := s
				n.Machine = 2
				n.Phase = 0
				yield("repoint machine after crash", n)
				n = s
				n.Template = 2
				n.Phase = 0
				yield("delete template after crash", n)
			}
		case "SessionLifecycle":
			if s.Published && s.Reference && s.SameIP {
				n := s
				if !n.Tombstone {
					n.SSH = true
				}
				n.Reference = false
				yield("classify old placement", n)
			}
			if s.Reservation {
				n := s
				n.Reservation = false
				yield("release reservation", n)
			}
			if s.Published && s.Phase >= 1 && !s.Admission {
				owner := "old"
				if s.Reloaded {
					owner = "new"
				}
				dead := map[string]struct{}{}
				if s.DeadBlocked {
					dead["old"] = struct{}{}
				}
				if a.mutant == "clear_block_early" {
					delete(dead, "old")
				}
				if a.mutant == "ignore_owner" {
					owner = "old"
				}
				if Ec2AdmissionAllowed("old", owner, dead) {
					s.Admission = true
					yield("release delayed admission", s)
				}
			}
		}
	}
}
func ec2CleanupSystem(mutant string) *modelcheck.System[ec2CleanupModel] {
	sys := modelcheck.New(ec2CleanupModel{DeadBlocked: true, Tombstone: true, Reference: true, Reservation: true})
	for _, n := range []string{"DaemonRunner", "CloudAWS", "ManualCLI", "SessionLifecycle"} {
		sys.Actor(ec2CleanupActor{name: n, mutant: mutant})
	}
	return sys.Invariant("never_destroy_published_vm", func(s ec2CleanupModel) error {
		if s.Published && s.DestroyedNew {
			return fmt.Errorf("destroyed published vm")
		}
		return nil
	}).
		Invariant("no_ssh_to_new_vm_for_old_placement", func(s ec2CleanupModel) error {
			if s.SSH {
				return fmt.Errorf("SSH to recycled address")
			}
			return nil
		}).
		Invariant("no_new_admission_to_confirmed_dead_op", func(s ec2CleanupModel) error {
			if s.Admission {
				return fmt.Errorf("old admission")
			}
			return nil
		}).
		Recoverable("settled", func(s ec2CleanupModel) bool {
			return s.Phase >= 3 && (!s.Tombstone || s.Reference || s.Reservation || s.Paused)
		}, "DaemonRunner", "ManualCLI", "SessionLifecycle").
		Acyclic("daemon_progress", "DaemonRunner").
		Reachable("spend_cap_after_fencing", func(s ec2CleanupModel) bool { return s.Fenced && s.SpendPaused }).
		Reachable("post_swap_warning_lineage", func(s ec2CleanupModel) bool { return s.Warning && s.Lineage }).
		Reachable("same_ip_old_destroy", func(s ec2CleanupModel) bool { return s.SameIP && s.OldDestroyed && s.Tombstone }).
		Reachable("ambiguous_pause", func(s ec2CleanupModel) bool { return s.Published && s.Paused })
}
func TestEc2ReplaceMachineCleanupModel(t *testing.T) {
	r := ec2CleanupSystem("").Explore(modelcheck.Options{Workers: 1})
	if r.Truncated || len(r.Violations) > 0 {
		t.Fatalf("%+v", r.Violations)
	}
	t.Logf("%d states %d edges; %v", r.States, r.Edges, r.Coverage)
}
func TestEc2ReplaceMachineCleanupMutants(t *testing.T) {
	for _, tc := range []struct{ mutant, property string }{{"clean_mismatch", "never_destroy_published_vm"}, {"drop_tombstone", "no_ssh_to_new_vm_for_old_placement"}, {"clear_block_early", "no_new_admission_to_confirmed_dead_op"}, {"ignore_owner", "no_new_admission_to_confirmed_dead_op"}} {
		t.Run(tc.mutant, func(t *testing.T) {
			r := ec2CleanupSystem(tc.mutant).Explore(modelcheck.Options{Workers: 1, StopOnProperty: tc.property})
			if _, ok := r.Violation(tc.property); !ok {
				t.Fatal("mutant survived")
			}
		})
	}
}

func TestEc2ReplaceMachineSwapDestroyedRecords(t *testing.T) {
	old := Ec2SwapInput{MachineMatchesOld: true, TargetMatchesOld: true, HostReady: true}
	newConfig := Ec2SwapInput{MachineMatchesNew: true, TargetMatchesNew: true, HostReady: true}
	for _, tc := range []struct {
		name  string
		input Ec2SwapInput
		want  Ec2SwapEffect
	}{
		{"old destroyed after publish", Ec2SwapInput{MachineMatchesNew: true, TargetMatchesNew: true, OldDestroyRequested: true, HostReady: true}, Ec2SwapEffectAlreadySwappedRollForward},
		{"old destroyed before publish with ready VM pauses", Ec2SwapInput{MachineMatchesOld: true, TargetMatchesOld: true, OldDestroyRequested: true, HostReady: true}, Ec2SwapEffectPauseForManualCleanup},
		{"old destroyed before publish with new already gone cancels", Ec2SwapInput{MachineMatchesOld: true, TargetMatchesOld: true, OldDestroyRequested: true, NewRecordMissingOrDestroyed: true, HostReady: true}, Ec2SwapEffectCancelNewAttemptDestroyed},
		{"new destroyed before publish", Ec2SwapInput{MachineMatchesOld: true, TargetMatchesOld: true, NewRecordMissingOrDestroyed: true, HostReady: true}, Ec2SwapEffectCancelNewAttemptDestroyed},
		{"new destroyed after publish", Ec2SwapInput{MachineMatchesNew: true, TargetMatchesNew: true, NewRecordMissingOrDestroyed: true, HostReady: true}, Ec2SwapEffectPauseForManualCleanup},
		{"mismatch after publish", Ec2SwapInput{MachineMatchesNew: true, TargetMatchesOld: true, OldDestroyRequested: true, HostReady: true}, Ec2SwapEffectPauseForManualCleanup},
		{"old ready", old, Ec2SwapEffectProceed}, {"new ready", newConfig, Ec2SwapEffectAlreadySwappedRollForward},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Ec2SwapDecision(tc.input); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestEc2FenceParkedSubagent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input Ec2FenceMemberInput
		want  Ec2FenceDecision
	}{
		{"reviewer", Ec2FenceMemberInput{ParkedSubagent: true, Reviewer: true, HasRecoveryCopy: true, AutoResumeEligible: true}, Ec2FenceRetireToLostReviewer},
		{"borrowed", Ec2FenceMemberInput{ParkedSubagent: true, Borrowed: true, HasRecoveryCopy: true, AutoResumeEligible: true}, Ec2FenceRetireToLostParkedSuppressed},
		{"unmirrored", Ec2FenceMemberInput{ParkedSubagent: true}, Ec2FenceRetireToLostParkedSuppressed},
		{"mirrored", Ec2FenceMemberInput{ParkedSubagent: true, HasRecoveryCopy: true, AutoResumeEligible: true}, Ec2FenceRetireToAutoSuspended},
		{"pending wake", Ec2FenceMemberInput{ParkedSubagent: true, HasPendingWake: true, HasRecoveryCopy: true, AutoResumeEligible: true}, Ec2FenceRetireToErrorAutoResume},
		{"top level", Ec2FenceMemberInput{HasRecoveryCopy: true, AutoResumeEligible: true}, Ec2FenceRetireToErrorAutoResume},
		{"manual", Ec2FenceMemberInput{ParkedSubagent: true, HasRecoveryCopy: true}, Ec2FenceRetireToErrorManualOnly},
	} {
		tc.input.HasTarget = true
		if got := Ec2FenceMemberDecision(tc.input); got != tc.want {
			t.Fatalf("parked %s classified as %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The mutant copy differs only at the selected guard.
func ec2MutatedProvisionDecision(i Ec2ProvisionStepInput, mutant string) Ec2ProvisionDecision {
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
	if (i.DestroyRequested && mutant != "ignore_destroy") || i.ConfigChanged {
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
		if mutant != "ignore_disposition" {
			if i.CleanupSettled {
				d.Effect = Ec2ProvisionFail
			} else {
				d.Effect = Ec2ProvisionCleanAttempt
			}
			return d
		}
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
	if i.LaunchUncertain && mutant != "uncertain_rotation" {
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
	if i.EipAllocationPending && mutant != "ignore_eip" {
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

func ec2FenceWithoutNilGuard(i Ec2FenceMemberInput) Ec2FenceDecision {
	i.HasTarget = true
	return Ec2FenceMemberDecision(i)
}

func ec2ResumeWithoutPreserve(i Ec2ResumeOriginInput) Ec2ResumeDecision {

	if i.State == SessionStateError && !i.HasTarget && i.UpdatedAt == i.ExpectedUpdatedAt && i.PublishedMirrorAtMs != nil && i.OwnedCheckout && i.AdditionalMounts == 0 && i.DestinationMatches && i.MirrorVerified {
		return Ec2ResumeStart
	}
	return Ec2ResumeSkip
}

func ec2FinishWithoutVersion(i Ec2ChildFinishDeliveryInput) bool {
	return i.ObservedState == i.CurrentState && !i.AlreadyDelivered && !i.ParkedSuppressed && !(i.PendingAutoResumeMatch && i.CurrentState == SessionStateError)
}

func TestEc2PreprovisionGuards(t *testing.T) {
	for _, tc := range []struct {
		body            string
		parsed, trigger bool
	}{
		{`{"action":" Terminate ","time":"t"}`, true, true}, {`{"action":"stop"}`, true, false}, {`{"action":"hibernate"}`, true, false}, {`{"action":" "}`, false, false}, {"bad", false, false},
	} {
		a, when, ok := ParseEc2SpotInstanceAction([]byte(tc.body))
		if ok != tc.parsed || Ec2SpotActionTriggersPreprovision(a) != tc.trigger || tc.trigger && (a != "Terminate" || when != "t") {
			t.Fatal(tc.body)
		}
	}
	now := "2026-01-01T01:00:00Z"
	exceeded, recent := Ec2SpendCapPeek([]string{"2025-12-31T23:59:59Z", now}, now)
	if exceeded || len(recent) != 1 || recent[0] != now {
		t.Fatal(recent)
	}
	if exceeded, _ := Ec2SpendCapPeek([]string{now, now}, now); !exceeded {
		t.Fatal("cap ignored")
	}
	for _, phase := range []Ec2HostReplacementPhase{Ec2ReplacementPhasePreprovisioning, Ec2ReplacementPhasePreprovisionAborted, Ec2ReplacementPhaseCompleted, Ec2ReplacementPhaseFencing, Ec2ReplacementPhasePaused} {
		watch := phase == Ec2ReplacementPhasePreprovisioning || phase == Ec2ReplacementPhasePreprovisionAborted
		if Ec2ReplacementAllowsImdsWatcher(phase) != watch || Ec2ReplacementBlocksAdmission(phase) != (!watch && phase != Ec2ReplacementPhaseCompleted) {
			t.Fatal(phase)
		}
	}
	if Ec2PreprovisionConfirmDecision(Ec2PreprovisionShuttingDown, true) != Ec2PreprovisionWait || Ec2PreprovisionConfirmDecision(Ec2PreprovisionRejected, false) != Ec2PreprovisionCancel || Ec2PreprovisionConfirmDecision(Ec2PreprovisionAuthFailed, false) != Ec2PreprovisionAbort {
		t.Fatal("incorrect AWS verdict")
	}
}

type ec2PreModel struct {
	Phase                                                  Ec2HostReplacementPhase
	Attempt                                                Ec2AttemptDisposition
	Paid                                                   int
	Confirmed, Exhausted, Deferred, Released, Fenced, Done bool
}

func (s ec2PreModel) Clone() ec2PreModel { return s }
func (s ec2PreModel) Key() string        { return fmt.Sprintf("%+v", s) }

type ec2PreActor string

func (a ec2PreActor) Name() string { return "Runner" }
func (a ec2PreActor) Moves(s ec2PreModel) iter.Seq2[string, ec2PreModel] {
	return func(yield func(string, ec2PreModel) bool) {
		if s.Done {
			return
		}
		op := "attempt"
		input := Ec2ProvisionStepInput{Preprovisioning: s.Phase == Ec2ReplacementPhasePreprovisioning, PlacementCount: 1}
		if s.Exhausted {
			input.CurrentAttemptIndex = 1
		}
		if s.Paid > 0 {
			input.CurrentAttemptOperation = &op
			input.Disposition = &s.Attempt
			input.AttemptExists = true
			input.InstanceID = "i"
			input.HostReady = s.Attempt == Ec2AttemptReady
		}
		step := Ec2ProvisionStepDecision(input)
		switch s.Phase {
		case Ec2ReplacementPhasePreprovisioning:
			if step.Effect == Ec2ProvisionSweepAndPrepare {
				ready := s
				ready.Paid++
				ready.Attempt = Ec2AttemptReady
				yield("ready", ready)
				uncertain := ready
				uncertain.Attempt = Ec2AttemptDispositionPreprovisionPaused
				yield("uncertain", uncertain)
				ready.Deferred = true
				ready.Attempt = Ec2AttemptDispositionEipDeferred
				yield("quota", ready)
				s.Exhausted = true
				yield("refused", s)
				return
			}
			if s.Attempt == Ec2AttemptDispositionPreprovisionPaused && (step.Effect != Ec2ProvisionWait || a == "uncertain") {
				s.Done = true
				yield("abandoned confirmation", s)
				return
			}
			if step.Effect != Ec2ProvisionWait && step.Effect != Ec2ProvisionReady {
				s.Phase = Ec2ReplacementPhaseFailed
				s.Done = true
				yield("failed", s)
				return
			}
			for _, confirmed := range []bool{false, true} {
				n := s
				if !confirmed && s.Attempt == Ec2AttemptDispositionPreprovisionPaused {
					continue
				}
				n.Confirmed = confirmed
				status := Ec2PreprovisionLive
				if confirmed {
					status = Ec2PreprovisionConfirmed
				}
				switch Ec2PreprovisionConfirmDecision(status, !confirmed) {
				case Ec2PreprovisionFence:
					n.Phase = Ec2ReplacementPhaseFencing
					if a == "admission" {
						n.Confirmed = false
					}
					if a == "exhaustion" && n.Exhausted {
						n.Done = true
					}
				case Ec2PreprovisionAbort:
					n.Phase = Ec2ReplacementPhasePreprovisionAborted
					n.Done = true
					if a != "cleanup" {
						n.Paid = 0
					}
				}
				yield("AWS verdict", n)
			}
		case Ec2ReplacementPhaseFencing:
			s.Fenced = true
			s.Phase = Ec2ReplacementPhaseReleasingOldEIP
			yield("fence", s)
		case Ec2ReplacementPhaseReleasingOldEIP:
			s.Released = true
			s.Phase = Ec2ReplacementPhaseProvisioning
			yield("release", s)
		case Ec2ReplacementPhaseProvisioning:
			if s.Attempt == Ec2AttemptDispositionPreprovisionPaused && step.Effect != Ec2ProvisionPause {
				s.Paid++
			}
			if a == "duplicate" {
				s.Paid++
			}
			if s.Deferred && (a == "resume" || step.Effect != Ec2ProvisionLaunchOrContinue || step.Operation != op) {
				s.Released = false
			}
			s.Done = true
			yield("finish", s)
		}
	}
}
func TestEc2PreprovisionModel(t *testing.T) {
	checks := map[ec2PreActor]func(ec2PreModel) bool{
		"uncertain": func(s ec2PreModel) bool {
			return s.Attempt != Ec2AttemptDispositionPreprovisionPaused || !s.Done || s.Confirmed && s.Fenced && s.Released && s.Paid == 1
		},
		"admission": func(s ec2PreModel) bool { return s.Confirmed || !Ec2ReplacementBlocksAdmission(s.Phase) },
		"duplicate": func(s ec2PreModel) bool { return s.Paid <= 1 },
		"cleanup": func(s ec2PreModel) bool {
			if s.Phase != Ec2ReplacementPhasePreprovisionAborted {
				return true
			}
			prev := Ec2HostReplacementRecord{Phase: s.Phase, OldOperation: "old", ReapTimestamps: []string{"first"}}
			d := Ec2ClaimLineageDecision(&prev, "old", "next", "now")
			return s.Paid == 0 && d.Allowed && len(d.ReapTimestamps) == 1 && d.ReapTimestamps[0] == "first"
		},
		"resume": func(s ec2PreModel) bool { return !s.Done || !s.Deferred || !s.Confirmed || s.Released && s.Paid == 1 },
		"exhaustion": func(s ec2PreModel) bool {
			return !s.Exhausted || !s.Done || s.Fenced || s.Phase == Ec2ReplacementPhasePreprovisionAborted
		},
	}
	for _, mutant := range []ec2PreActor{"", "admission", "duplicate", "cleanup", "resume", "exhaustion", "uncertain"} {
		sys := modelcheck.New(ec2PreModel{Phase: Ec2ReplacementPhasePreprovisioning})
		sys.Actor(mutant)
		for name, check := range checks {
			sys.Invariant(string(name), func(s ec2PreModel) error {
				if !check(s) {
					return fmt.Errorf("invalid state %+v", s)
				}
				return nil
			})
		}
		result := sys.Explore(modelcheck.Options{Workers: 1})
		if mutant == "" {
			if result.Truncated || len(result.Violations) > 0 {
				t.Fatalf("model: %+v", result.Violations)
			}
		} else if _, ok := result.Violation(string(mutant)); !ok {
			t.Fatalf("mutant %s survived", mutant)
		}
	}
}

func TestEc2PausedBeforeFencing(t *testing.T) {
	op, msg := "attempt", "cleanup required"
	paused := Ec2AttemptDispositionPreprovisionPaused
	row := Ec2HostReplacementRecord{Phase: Ec2ReplacementPhasePaused, CurrentAttemptDisposition: &paused, CurrentAttemptOperation: &op, LastError: &msg}
	if !row.PausedBeforeFencing() {
		t.Fatal("lost outstanding fence")
	}
	for _, phase := range []Ec2HostReplacementPhase{Ec2ReplacementPhaseFencing, Ec2ReplacementPhaseReleasingOldEIP, Ec2ReplacementPhaseProvisioning} {
		next := row
		next.Phase = phase
		next.PauseAfterFencing()
		if next.Phase != Ec2ReplacementPhasePaused || next.PausedBeforeFencing() || next.CurrentAttemptDisposition != nil || next.CurrentAttemptOperation != &op || next.LastError != &msg {
			t.Fatalf("pause from %s: %+v", phase, next)
		}
	}
}

func TestEc2FenceReleased(t *testing.T) {
	paused := Ec2AttemptDispositionPreprovisionPaused
	for _, tc := range []struct {
		phase       Ec2HostReplacementPhase
		disposition *Ec2AttemptDisposition
		released    bool
	}{
		{Ec2ReplacementPhasePreprovisioning, nil, false},
		{Ec2ReplacementPhasePreprovisionAborted, nil, false},
		{Ec2ReplacementPhaseFencing, nil, false},
		{Ec2ReplacementPhaseReleasingOldEIP, nil, false},
		{Ec2ReplacementPhaseProvisioning, nil, false},
		{Ec2ReplacementPhaseSwappingTarget, nil, false},
		{Ec2ReplacementPhaseResumingSessions, nil, true},
		{Ec2ReplacementPhaseCleaningOldHost, nil, true},
		{Ec2ReplacementPhaseCompleted, nil, true},
		{Ec2ReplacementPhaseFailed, nil, true},
		{Ec2ReplacementPhaseCancelled, nil, true},
		{Ec2ReplacementPhasePaused, &paused, false},
		{Ec2ReplacementPhasePaused, nil, true},
		{"unknown", nil, false},
	} {
		row := Ec2HostReplacementRecord{OldOperation: "old", Phase: tc.phase, CurrentAttemptDisposition: tc.disposition}
		if row.FenceReleased() != tc.released {
			t.Errorf("%s paused before fencing=%v: want released=%v", tc.phase, row.PausedBeforeFencing(), tc.released)
		}
		if row.FenceReleased() && Ec2ClaimLineageDecision(&row, "old", "new", "2026-01-01T00:00:00Z").Allowed {
			t.Errorf("%s allowed reclaiming a released operation", tc.phase)
		}
	}
}
