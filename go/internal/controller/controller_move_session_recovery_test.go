// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/move_session/recovery.rs.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func recoveryTestTarget(name string) core.TargetLocator {
	return core.TargetLocatorLocalBare{WorkerRoot: "/tmp/" + name}
}

func sampleLegacyOp(phase core.LegacyMovePhase, queueStarted bool) core.LegacyMoveOperation {
	return core.LegacyMoveOperation{
		Selection:                   nil,
		QuotaStopReason:             nil,
		QuotaContinuation:           nil,
		PreparedDestination:         nil,
		AcknowledgeInterruption:     false,
		Handoff:                     nil,
		SourceCheckpointOnly:        false,
		InPlace:                     false,
		OperationID:                 "legacy-op-1",
		SourceProfileID:             "p1",
		SourceTargetTemplateID:      "local",
		SourceTarget:                recoveryTestTarget("src"),
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           recoveryTestTarget("dst"),
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          ctlStr("store-dst"),
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionStart,
		Phase:                       phase,
		QueueAdmissionStarted:       queueStarted,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}
}

func sampleCurrentOp(phase core.MovePhase) core.MoveOperation {
	return core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                nil,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		SourceCheckpointOnly:         false,
		InPlace:                      false,
		OperationID:                  "op-new-1",
		Selection: core.MoveSelection{
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           []string{},
			ClearResourceAllocation: false,
			SessionID:               "sess-1",
			ProfileID:               ctlStr("p2"),
			TargetTemplateID:        ctlStr("remote"),
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
			Subagents:               nil,

			OracleChoice: nil,
		},
		SourceProfileID:             "p1",
		SourceTargetTemplateID:      "local",
		SourceTarget:                recoveryTestTarget("src"),
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           recoveryTestTarget("dst"),
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          ctlStr("store-dst"),
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionStart,
		Phase:                       phase,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}
}

func TestCurrentMoveCrashBeforeAndAfterDestinationOwnsCommitPoint(t *testing.T) {
	for _, phase := range []core.MovePhase{
		core.MovePhaseCapturing,
		core.MovePhaseTransferring,
		core.MovePhaseRestoring,
		core.MovePhaseDestinationStarting,
	} {
		operation := sampleCurrentOp(phase)
		if got := ClassifyMoveOwnership(&operation); got != MoveOwnershipSource {
			t.Fatalf("%s: ownership = %v, want source", phase, got)
		}
	}
	for _, phase := range []core.MovePhase{
		core.MovePhaseDestinationOwns,
		core.MovePhaseSourceRetired,
		core.MovePhaseQueueAdmitted,
	} {
		operation := sampleCurrentOp(phase)
		if got := ClassifyMoveOwnership(&operation); got != MoveOwnershipDestination {
			t.Fatalf("%s: ownership = %v, want destination", phase, got)
		}
	}
}

func TestLegacyMoveOwnershipSourceRollbackAndDestinationFinishForward(t *testing.T) {
	// Source-owned legacy phases roll back to source.
	for _, phase := range []core.LegacyMovePhase{
		core.LegacyMovePhasePreparing,
		core.LegacyMovePhaseClosingSource,
		core.LegacyMovePhaseResumingDestination,
	} {
		operation := sampleLegacyOp(phase, false)
		if got := ClassifyLegacyMoveOwnership(&operation, nil); got != MoveOwnershipSource {
			t.Fatalf("%s: ownership = %v, want source", phase, got)
		}
	}

	// StartingQueue is destination-owned.
	starting := sampleLegacyOp(core.LegacyMovePhaseStartingQueue, true)
	if got := ClassifyLegacyMoveOwnership(&starting, nil); got != MoveOwnershipDestination {
		t.Fatalf("ownership = %v, want destination", got)
	}

	// Legacy JSON decodes via StoredMoveOperation::Legacy.
	encoded, err := json.Marshal(starting)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := core.DecodeStoredMoveOperationJSON(string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Legacy == nil {
		t.Fatalf("a legacy row decoded as the current shape: %+v", stored)
	}
}

// sharedGrantStore is the test's `SharedStore`: one in-memory store behind
// handles that can be cloned.
type sharedGrantStore struct {
	inner *InMemoryGrantStore
}

func (s sharedGrantStore) Coordination() *Ec2GrantCoordination {
	return s.inner.Coordination()
}

func (s sharedGrantStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	return s.inner.WithTransaction(f)
}

// stubEc2 is the test's `StubEc2`: the security group rules, in memory.
type stubEc2 struct {
	mu    sync.Mutex
	rules []stubEc2Rule
}

type stubEc2Rule struct {
	securityGroup string
	rule          Ec2IngressRule
}

func (s *stubEc2) DescribeInstance(instanceID string, _ *string, _ *string) (Ec2InstanceNetwork, error) {
	return Ec2InstanceNetwork{}, errors.New("no instance " + instanceID)
}

func (s *stubEc2) DescribeIngressRules(groupID string, _ *string, _ *string) ([]Ec2IngressRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rules []Ec2IngressRule
	for _, entry := range s.rules {
		if entry.securityGroup == groupID {
			rules = append(rules, entry.rule)
		}
	}
	return rules, nil
}

func (s *stubEc2) AuthorizeIngress(key *Ec2GrantKey, _ *Ec2GrantRoute, description string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = append(s.rules, stubEc2Rule{
		securityGroup: key.SecurityGroupID,
		rule:          Ec2IngressRule{CidrIP: key.CidrIP, Port: key.Port, Description: &description},
	})
	return nil
}

func (s *stubEc2) RevokeIngress(key *Ec2GrantKey, _ *Ec2GrantRoute) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.rules[:0]
	for _, entry := range s.rules {
		if !(entry.securityGroup == key.SecurityGroupID && entry.rule.CidrIP == key.CidrIP && entry.rule.Port == key.Port) {
			kept = append(kept, entry)
		}
	}
	s.rules = kept
	return nil
}

type stalledGroupClient struct {
	stubEc2
	revoked chan struct{}
}

func (s *stalledGroupClient) DescribeIngressRules(groupID string, region, profile *string) ([]Ec2IngressRule, error) {
	if groupID == "sg-a" {
		select {
		case <-s.revoked:
			return nil, context.DeadlineExceeded
		case <-time.After(moveSourceCleanupTimeout):
			return nil, errors.New("other group was blocked")
		}
	}
	return s.stubEc2.DescribeIngressRules(groupID, region, profile)
}

func (s *stalledGroupClient) RevokeIngress(key *Ec2GrantKey, route *Ec2GrantRoute) error {
	err := s.stubEc2.RevokeIngress(key, route)
	close(s.revoked)
	return err
}

func TestReconcileMovesCleansOtherGroupsWhileOneLookupStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &stalledGroupClient{revoked: make(chan struct{})}
		store := NewInMemoryGrantStore()
		for _, group := range []string{"sg-a", "sg-b"} {
			key := Ec2GrantKeySSH(group, "192.0.2.1/32")
			ec2Seed(t, &store, Ec2GrantRecord{Key: key, State: Ec2GrantStateInstalled, AttemptID: 1})
			requireNoError(t, client.AuthorizeIngress(&key, &Ec2GrantRoute{}, GrantDescription("daemon")))
		}
		report, err := ReconcileEC2GrantsLive(&store, client, "daemon")
		if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) || report.RevokedRules != 1 {
			t.Fatalf("report=%+v error=%v", report, err)
		}
		left := store.Snapshot()
		if len(left) != 1 || left[Ec2GrantKeySSH("sg-a", "192.0.2.1/32")].State != Ec2GrantStateRemoving {
			t.Fatalf("pending grants=%+v", left)
		}
	})
}

func TestStartupPruneAndLiveReconcilePreserveConcurrentNewMoves(t *testing.T) {
	skipWhenUnported(t, func() {
		memory := NewInMemoryGrantStore()
		shared := sharedGrantStore{inner: &memory}
		client := &stubEc2{}
		deadKey := Ec2GrantKeySSH("sg-1", "10.0.0.1/32")
		liveKey := Ec2GrantKeySSH("sg-1", "10.0.0.2/32")

		// Pre-crash grant for an operation no longer active at startup.
		if _, err := shared.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
			records[deadKey] = Ec2GrantRecord{
				Key:          deadKey,
				State:        Ec2GrantStateInstalled,
				Users:        map[string]struct{}{"op-dead": {}},
				AbsentChecks: 0,
				AttemptID:    1,
				Route:        Ec2GrantRoute{},
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := client.AuthorizeIngress(&deadKey, &Ec2GrantRoute{}, "mj-move-grant:daemon-1"); err != nil {
			t.Fatal(err)
		}

		// 1. Startup prunes dead pre-crash users synchronously (before live admission).
		pending, err := PruneStaleEC2GrantUsers(shared, map[string]struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if pending != 1 {
			t.Fatalf("pending = %d, want 1", pending)
		}

		// 2. A new Move is admitted concurrently after startup and acquires `live_key`.
		if _, err := shared.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
			records[liveKey] = Ec2GrantRecord{
				Key:          liveKey,
				State:        Ec2GrantStateInstalled,
				Users:        map[string]struct{}{"op-new-concurrent": {}},
				AbsentChecks: 0,
				AttemptID:    2,
				Route:        Ec2GrantRoute{},
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := client.AuthorizeIngress(&liveKey, &Ec2GrantRoute{}, "mj-move-grant:daemon-1"); err != nil {
			t.Fatal(err)
		}

		// 3. Background live reconciliation revokes the dead pre-crash rule
		//    WITHOUT touching the concurrent new Move's grant.
		report, err := ReconcileEC2GrantsLive(shared, client, "daemon-1")
		if err != nil {
			t.Fatal(err)
		}
		if report.RevokedRules != 1 {
			t.Fatalf("revoked rules = %d, want 1", report.RevokedRules)
		}
		if report.RemainingPending != 0 {
			t.Fatalf("remaining pending = %d, want 0", report.RemainingPending)
		}
		remaining, err := client.DescribeIngressRules("sg-1", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(remaining) != 1 {
			t.Fatalf("remaining rules = %d, want 1: %+v", len(remaining), remaining)
		}
		if remaining[0].CidrIP != "10.0.0.2/32" {
			t.Fatalf("remaining rule = %q", remaining[0].CidrIP)
		}
		snapshot := shared.inner.Snapshot()
		if _, ok := snapshot[deadKey]; ok {
			t.Fatal("the dead grant's record survived")
		}
		live, ok := snapshot[liveKey]
		if !ok {
			t.Fatal("the concurrent Move's record was removed")
		}
		if _, ok := live.Users["op-new-concurrent"]; !ok {
			t.Fatalf("the concurrent Move's user was pruned: %+v", live.Users)
		}
	})
}

// A handoff can interrupt before a parked source starts its checkpoint worker.
func TestInterruptedParkedCrossTargetCaptureResumesWithoutCheckpoint(t *testing.T) {
	operation := sampleCurrentOp(core.MovePhaseCapturing)
	operation.DestinationTarget = nil
	core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCaptureStarted})
	if operation.Checkpoint != nil || operation.SourceSnapshot != nil || operation.RecoverySession != nil {
		t.Fatal("fixture unexpectedly has a captured source")
	}
	session := core.SessionRecord{State: core.SessionStateParked}
	continuation := core.MoveMachineRecover(core.RecoveryImage{Operation: &operation, Session: &core.RecoverySession{Record: &session}}).Continuation
	if continuation == nil || *continuation != core.RecoveryContinuationResumeCapture {
		t.Fatalf("parked capture continuation = %v, want resume capture", continuation)
	}
	operation.CancellationRequested = true
	if got := core.RecoveryContinuationOf(&operation, session.State); got != core.RecoveryContinuationRecoverCapture {
		t.Fatalf("cancelled parked capture continuation = %v", got)
	}
	operation.CancellationRequested = false
	operation.InPlace = true
	if got := core.RecoveryContinuationOf(&operation, session.State); got != core.RecoveryContinuationRecoverCapture {
		t.Fatalf("in-place parked capture continuation = %v", got)
	}
}

func TestParkedRecoveryReusesRetainedCheckpoint(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	op := sampleCurrentOp(core.MovePhaseCapturing)
	op.DestinationTarget = nil
	op.Checkpoint = &core.CheckpointMetadata{ArchivePath: "retained"}
	session := core.SessionRecord{ID: op.Selection.SessionID, State: core.SessionStateParked}
	op.RecoverySession = &session
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	controller := Controller{State: state}
	relay := MoveSourceRelay{}
	err := controller.executeCrossTargetMove(context.Background(), nil, &op, nil, suspendCancellingFailingExecutor{}, nil, &relay)
	if err == nil || !strings.Contains(err.Error(), "move cancelled after source capture") {
		t.Fatalf("expected retained checkpoint to reach post-capture cancellation, got %v", err)
	}
}

func TestParkedRetainedMoveResumeValidation(t *testing.T) {
	source := core.SessionRecord{ID: "parked-source", State: core.SessionStateParked, Target: recoveryTestTarget("source")}
	move := sampleCurrentOp(core.MovePhaseTransferring)
	move.RecoverySession = &source
	move.Checkpoint = &core.CheckpointMetadata{ArchivePath: "verified-checkpoint"}
	if err := validateResumeSourceState(&source, &move, false); err != nil {
		t.Fatal(err)
	}
	move.Checkpoint = nil
	if err := validateResumeSourceState(&source, &move, true); err != nil {
		t.Fatal(err)
	}
	if err := validateResumeSourceState(&source, &move, false); err == nil {
		t.Fatal("accepted parked source without capture")
	}
	if err := validateResumeSourceState(&source, nil, true); err == nil {
		t.Fatal("ordinary resume accepted parked source")
	}
	move.InPlace = true
	if err := validateResumeSourceState(&source, &move, true); err == nil {
		t.Fatal("in-place move accepted parked source")
	}
	move.InPlace = false
	move.RecoverySession = nil
	if err := validateResumeSourceState(&source, &move, true); err == nil {
		t.Fatal("accepted source without retained environment")
	}
}

// A Move that an earlier release accepted has already lost its saved container
// settings. The daemon that restores its destination words the line from the
// retained source. A daemon that finds the destination ready does not: the
// earlier release has recorded the line there.
func TestAMoveAcceptedByAnEarlierReleaseStillSaysWhichSettingsItDropped(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_EARLIER_RELEASE_SETTINGS", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("earlier-release-move")
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local-bare"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), session.ID)}
	session.ResourceAllocation, session.AdditionalMounts = nil, nil
	requireNoError(t, store.SaveSession(&session))
	controller := Controller{State: core.NewStateState()}
	accepted := session
	accepted.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	operation := SourceRecoveryOperation(&session)
	operation.RecoverySession = &accepted
	operation.Phase = core.MovePhaseDestinationOwns

	requireNoError(t, controller.commitMoveDestinationOwns(&operation, &session, nil))
	notices, err := store.LoadSessionNotices(session.ID)
	requireNoError(t, err)
	if len(notices) != 0 {
		t.Fatalf("the ready destination already has the line: %+v", notices)
	}
	requireNoError(t, controller.commitMoveDestinationOwns(&operation, &session, operation.RecoverySession))
	notices, err = store.LoadSessionNotices(session.ID)
	requireNoError(t, err)
	if len(notices) != 1 || notices[0].CommandID != operation.OperationID+"-settings-notice" ||
		notices[0].Text != "This session's container size doesn't apply on a bare target and was dropped." {
		t.Fatalf("notices = %+v", notices)
	}
}
