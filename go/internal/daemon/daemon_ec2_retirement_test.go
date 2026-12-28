package daemon

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func retirementService(t *testing.T, state *RuntimeState, backoff time.Duration) *ec2ReplacementService {
	t.Helper()
	s := newEc2ReplacementServiceWithConfig(state, t.Context(), ec2ReplacementServiceConfig{retryBaseBackoff: backoff, retryMaxBackoff: backoff})
	state.setEc2ReplacementService(s)
	t.Cleanup(func() { s.stop(); state.setEc2ReplacementService(nil) })
	return s
}

func releaseTestFence(t *testing.T, op string, contested *RuntimeState) core.Ec2HostReplacementRecord {
	t.Helper()
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: op}))
	row := core.Ec2HostReplacementRecord{TargetName: op, ReplacementID: op, OldOperation: op, Phase: core.Ec2ReplacementPhaseSwappingTarget, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if contested != nil {
		identity := filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519")
		summary, err := contested.fenceConfirmedDeadEc2Host(t.Context(), row, identity)
		resumeMust(t, err)
		if len(summary.SkippedSessions) == 0 || len(summary.FencedSessions) != 0 {
			t.Fatalf("expected contested group at swap: %+v", summary)
		}
	}
	released, changed, err := store.UpdateEc2HostReplacementCAS(op, op, row.Phase, func(current *core.Ec2HostReplacementRecord) error {
		current.Phase = core.Ec2ReplacementPhaseCompleted
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("release fence: %v %v", changed, err)
	}
	return released
}

func waitRetiredEnvironment(t *testing.T, s *ec2ReplacementService, identity string, owner core.SessionRecord) {
	t.Helper()
	lifecycleRegistryWait(t, "host retirement", func() bool {
		s.mu.Lock()
		_, pending := s.pendingDeadHosts[identity]
		s.mu.Unlock()
		return !pending
	})
	env, err := store.SessionEnvironment(owner.ID)
	resumeMust(t, err)
	if env == nil || env.Phase != store.EnvironmentPhaseReclaimed {
		t.Fatalf("environment after retirement: %+v", env)
	}
	if current := resumeDurableRecord(t, owner.ID); current == nil || current.Target != nil {
		t.Fatalf("owner after retirement: %+v", current)
	}
}

func TestDeadHostRetirementContestedGroup(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name       string
		kind       lifecycleKind
		childFirst bool
	}{
		{"suspend", lifecycleKindSuspend, false},
		{"move", lifecycleKindMove, true},
		{"park", lifecycleKindPark, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
			defer cancel()
			identity := filepath.Join(core.Ec2RecordsDir(), tc.name, "id_ed25519")
			owner := ec2PodmanTestSession(identity, tc.name, tc.name, core.SessionStateRunning, nil)
			resumeSaveSession(t, &owner)
			_, err := store.PublishGeneration(owner.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
			resumeMust(t, err)
			child := ec2PodmanTestSession(identity, tc.name+"-child", tc.name, core.SessionStateProvisioning, &owner.ID)
			child.TargetRuntime = nil
			rel := runtimeTestSubagent(child.ID, owner.ID)
			resumeMust(t, store.SaveSubagentSession(&child, &rel))
			state := testRuntimeStateLoadingTheStore(t)
			s := retirementService(t, state, time.Hour) // Only notifications can advance this test.
			start := func(id string, kind lifecycleKind) (func(), *atomic.Bool) {
				ready, release := make(chan struct{}), make(chan struct{})
				interrupted := new(atomic.Bool)
				waitWork := lifecycleReleaseOrCancelledWork(release)
				w, err := state.startOrJoinLifecycle(ctx, id, kind, func(workCtx context.Context, runtime *RuntimeState, sid string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
					control.GrantCommit()
					close(ready)
					res, err := waitWork(workCtx, runtime, sid, control, admission)
					interrupted.Store(control.interruptedForDeadHost())
					return res, err
				})
				resumeMust(t, err)
				t.Cleanup(w.Close)
				closeTestReceive(t, ready, "foreground admission")
				return func() {
					close(release)
					_, err := runtimeStateWaitLifecycleResult(ctx, w)
					resumeMust(t, err)
				}, interrupted
			}
			first, ownerInterrupted := start(owner.ID, tc.kind)
			second, childInterrupted := start(child.ID, lifecycleKindCreate)
			if tc.childFirst {
				first, second = second, first
			}
			releaseTestFence(t, tc.name, state)
			if ownerInterrupted.Load() != (tc.kind == lifecycleKindPark) {
				t.Fatalf("owner dead-host interruption after fence = %v, want %v", ownerInterrupted.Load(), tc.kind == lifecycleKindPark)
			}
			s.runOperation(ctx, tc.name, false)
			lifecycleRegistryWait(t, "contested group discovery", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return len(s.pendingDeadHosts[identity]) == 2
			})
			first()
			if got := resumeDurableRecord(t, owner.ID); got.Target == nil {
				t.Fatal("owner retired while a group member was running")
			}
			owner.UpdatedAt = "2026-12-01T00:00:00Z"
			resumeMust(t, store.SaveLifecycleSession(&owner))
			second()
			if ownerInterrupted.Load() != (tc.kind == lifecycleKindPark) {
				t.Fatalf("owner dead-host interruption = %v, want %v", ownerInterrupted.Load(), tc.kind == lifecycleKindPark)
			}
			if childInterrupted.Load() {
				t.Fatal("committed borrowed create was interrupted by dead-host fence")
			}
			waitRetiredEnvironment(t, s, identity, owner)
			if got := resumeDurableRecord(t, owner.ID); got.State != core.SessionStateError {
				t.Fatalf("mirrored owner: %+v", got)
			}
			if got := resumeDurableRecord(t, child.ID); got.State != core.SessionStateLost || got.Target != nil {
				t.Fatalf("borrower: %+v", got)
			}
		})
	}
}

func TestDeadHostRetirementRetriesBusyAndStaleGroup(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "busy", "id_ed25519")
	owner := ec2PodmanTestSession(identity, "a-busy", "busy", core.SessionStateRunning, nil)
	later := ec2PodmanTestSession(identity, "z-uncontested", "uncontested", core.SessionStateRunning, nil)
	resumeSaveSession(t, &owner)
	resumeSaveSession(t, &later)
	otherID := filepath.Join(core.Ec2RecordsDir(), "z-other-host", "id_ed25519")
	otherHost := ec2PodmanTestSession(otherID, "z-other-host", "other-host", core.SessionStateRunning, nil)
	resumeSaveSession(t, &otherHost)
	state := testRuntimeStateLoadingTheStore(t)
	s := retirementService(t, state, 10*time.Millisecond)
	guard, ok := state.sessionGate().ProjectMemorySyncSlot(owner.ID).TryExclusive()
	if !ok {
		t.Fatal("memory slot busy")
	}
	defer guard.Release()
	row := releaseTestFence(t, "busy", nil)
	otherRow := releaseTestFence(t, "z-other-host", nil)
	s.trackReleasedFence(&row)
	s.trackReleasedFence(&otherRow)
	// Later groups on the same host and other hosts must retire while the first group's guard is still held.
	lifecycleRegistryWait(t, "uncontested group and other host retired while first group busy", func() bool {
		return resumeDurableRecord(t, later.ID).Target == nil && resumeDurableRecord(t, otherHost.ID).Target == nil
	})
	if resumeDurableRecord(t, owner.ID).Target == nil {
		t.Fatal("busy group retired while memory guard was held")
	}
	// Make the already discovered version stale. No lifecycle sends a wake.
	owner.UpdatedAt = "2026-12-02T00:00:00Z"
	resumeMust(t, store.SaveLifecycleSession(&owner))
	guard.Release()
	waitRetiredEnvironment(t, s, identity, owner)
}

func TestDeadHostRetirementStartupAndDroppedIntent(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "startup", "id_ed25519")
	owner := ec2PodmanTestSession(identity, "startup", "startup", core.SessionStateParked, nil)
	resumeSaveSession(t, &owner)
	state := testRuntimeStateLoadingTheStore(t)
	intent := lifecycleIntent{state: state, sessionID: owner.ID, ticket: &lifecycleTicket{}}
	withOwner(state, func(o *runtimeStateOwner) struct{} {
		o.lifecycleIntents[owner.ID] = []*lifecycleTicket{intent.ticket}
		return struct{}{}
	})
	row := releaseTestFence(t, owner.ID, state)
	// A second replacement overwrites this target before a fresh service
	// can discover the still-contested session on the first host.
	row.ReplacementID, row.OldOperation = "second", "next"
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: row.OldOperation}))
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("second replacement: %v %v", ok, err)
	}
	// A later group on this host proves startup has already skipped the
	// contested group before we drop the intent. Only that drop can wake it.
	other := ec2PodmanTestSession(identity, "z-other", "other", core.SessionStateRunning, nil)
	resumeSaveSession(t, &other)
	s := retirementService(t, state, time.Hour)
	resumeMust(t, s.runStartupRecovery(t.Context()))
	lifecycleRegistryWait(t, "startup retirement of uncontested group", func() bool {
		return resumeDurableRecord(t, other.ID).Target == nil
	})
	if resumeDurableRecord(t, owner.ID).Target == nil {
		t.Fatal("startup ignored queued intent")
	}
	intent.Drop()
	waitRetiredEnvironment(t, s, identity, owner)
}

func TestDeadHostRetirementDropsUnauthorizedHost(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeStateLoadingTheStore(t)
	s := retirementService(t, state, 10*time.Millisecond)

	// Cancelled pre-provisioning without termination proof must drop without touching live sessions.
	liveID := filepath.Join(core.Ec2RecordsDir(), "cancelled-live", "id_ed25519")
	live := ec2PodmanTestSession(liveID, "cancelled-live", "cancelled-live", core.SessionStateRunning, nil)
	resumeSaveSession(t, &live)
	cancelled := core.Ec2HostReplacementRecord{
		TargetName: "spot-live", ReplacementID: "rep-live", OldOperation: "cancelled-live", OldInstanceID: "i-live",
		Region: "region", Account: "123", Phase: core.Ec2ReplacementPhaseCancelled,
		StartedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
	}
	if _, claimed, err := store.ClaimEc2HostReplacement(cancelled); err != nil || !claimed {
		t.Fatalf("claim cancelled row: claimed=%v err=%v", claimed, err)
	}
	s.trackReleasedFence(&cancelled)
	lifecycleRegistryWait(t, "drop non-terminated cancelled host", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, exists := s.pendingDeadHosts[liveID]
		return !exists
	})
	if resumeDurableRecord(t, live.ID).Target == nil {
		t.Fatal("retired live session on non-terminated cancelled host")
	}

	// Manual destruction alone must also drop without spinning.
	staleID := filepath.Join(core.Ec2RecordsDir(), "manual-op", "id_ed25519")
	stale := ec2PodmanTestSession(staleID, "manual-op", "manual-op", core.SessionStateRunning, nil)
	resumeSaveSession(t, &stale)
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "manual-op"}))
	s.trackDeadHostRetirement(staleID)
	lifecycleRegistryWait(t, "drop manual operation", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, exists := s.pendingDeadHosts[staleID]
		return !exists
	})
	if resumeDurableRecord(t, stale.ID).Target == nil {
		t.Fatal("retired session without a released replacement row")
	}
}

func TestDeadHostRetirementWaitsForPreSwapAdmissionPublication(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "preswap-admit", "id_ed25519")
	clean := filepath.Clean(identity)
	state := testRuntimeStateLoadingTheStore(t)
	s := retirementService(t, state, time.Hour)
	// Hold a pre-swap admission before any session placement is published.
	withOwner(state, func(o *runtimeStateOwner) struct{} {
		if o.preSwapAdmissions == nil {
			o.preSwapAdmissions = make(map[string]int)
		}
		o.preSwapAdmissions[clean] = 1
		return struct{}{}
	})
	row := releaseTestFence(t, "preswap-admit", nil)
	s.trackReleasedFence(&row)
	// First discovery finds zero groups, yet must keep the host pending while
	// the pre-swap admission can still publish a placement.
	lifecycleRegistryWait(t, "discovery recorded empty group while admission active", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		ids, exists := s.pendingDeadHosts[identity]
		return exists && ids != nil && len(ids) == 0
	})
	// Now the admitted operation publishes its old-host placement and releases its admission.
	late := ec2PodmanTestSession(identity, "late-published", "late", core.SessionStateRunning, nil)
	resumeSaveSession(t, &late)
	withOwner(state, func(o *runtimeStateOwner) struct{} {
		delete(o.preSwapAdmissions, clean)
		return struct{}{}
	})
	state.wakeDeadHostRetirementForIdentity(clean)
	waitRetiredEnvironment(t, s, identity, late)
}
