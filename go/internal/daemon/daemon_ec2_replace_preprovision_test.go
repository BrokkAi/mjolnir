package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementPreprovision(t *testing.T) {
	for _, mode := range []string{"ready", "quota", "restart", "false", "destroy", "cap", "exhausted", "cleanup-error", "auth", "manual", "shutting"} {
		t.Run(mode, func(t *testing.T) { testEc2Preprovision(t, mode) })
	}
}
func testEc2Preprovision(t *testing.T, mode string) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	id := "i-old"
	old.InstanceID = &id
	old.Region = "us-east-1"
	old.LaunchSpec.Zones = []string{"us-east-1a"}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	f.session.TargetRuntime.Kind = core.LocatorKindName(f.session.Target)
	mirror := int64(1)
	f.session.PublishedMirrorAtMs = &mirror
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration("session", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateFollowingStore(t)
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: true, allocated: 4}
	if mode == "quota" {
		fake.allocated = 5
	}
	ec2ReplacementAWSFixture(t, fake)
	start := time.Now().UTC()
	stamp := start.Format(time.RFC3339Nano)
	if mode == "cap" || mode == "false" {
		prev := core.Ec2HostReplacementRecord{TargetName: "spot", OldOperation: f.oldOp, ReplacementID: "prev", Phase: core.Ec2ReplacementPhaseCompleted, CompletedNewOperation: &oldOp, StartedAt: stamp, UpdatedAt: stamp}
		if _, ok, err := store.ClaimEc2HostReplacement(prev); err != nil || !ok {
			t.Fatal(err)
		}
		if _, ok, err := store.UpdateEc2HostReplacementCAS("spot", "prev", prev.Phase, func(row *core.Ec2HostReplacementRecord) error {
			row.ReapTimestamps = []string{stamp}
			if mode == "cap" {
				row.ReapTimestamps = append(row.ReapTimestamps, stamp)
			}
			return nil
		}); err != nil || !ok {
			t.Fatal(err)
		}
	}
	c := f.config()
	var flushes, launches, cleanups, steps atomic.Int32
	var expired atomic.Bool
	c.nowFunc = func() time.Time {
		if expired.Load() {
			return start.Add(6 * time.Minute)
		}
		return start
	}
	c.triggerLiveSync = func(context.Context, string, string) bool { flushes.Add(1); return true }
	c.executorFactory = func(context.Context) core.CommandExecutor { return fake }
	c.isAttached = func(context.Context, string) (bool, error) { return false, nil }
	c.prestageFunc = func(context.Context, core.Ec2HostReplacementRecord) {}
	c.resumeFunc = func(_ context.Context, candidate core.Ec2ResumeCandidate, target, _, _ string) (ec2HostResumeOutcome, error) {
		if candidate.SessionID != "session" || target != "spot" {
			return "", fmt.Errorf("unexpected resume %v", candidate)
		}
		return "resumed", nil
	}
	c.notify = func(msg string) { t.Log(msg) }
	c.provisionLocked = func(_ context.Context, root string, cloud *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
		steps.Add(1)
		attempt, ok, err := controller.LoadEc2Record(root, opts.OperationID)
		if err != nil || !ok {
			return controller.Ec2Record{}, fmt.Errorf("missing attempt: %v", err)
		}
		if mode == "exhausted" && opts.DeferEipOnLimit {
			return *attempt, controller.Ec2PlacementUnavailable("no capacity")
		}
		if attempt.InstanceID == nil {
			instance := fmt.Sprintf("i-new-%d", launches.Add(1))
			attempt.InstanceID = &instance
			attempt.State = controller.Ec2RecordStateActive
			attempt.LaunchAcknowledged = true
			if err := attempt.Save(root); err != nil {
				return *attempt, err
			}
		}
		if _, _, err := controller.Ec2AllocateAddressLocked(cloud, attempt, root); err != nil {
			if opts.DeferEipOnLimit && strings.Contains(err.Error(), "AddressLimitExceeded") && !attempt.EipAllocationPending {
				return *attempt, controller.ErrEc2ProvisionEipDeferred
			}
			return *attempt, err
		}
		platform := "linux/amd64"
		attempt.Platform = &platform
		attempt.HostReady = true
		return *attempt, attempt.Save(root)
	}
	c.cleanupLocked = func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, attempt *controller.Ec2Record, _ bool) error {
		if attempt.Operation == oldOp || mode == "cleanup-error" {
			return fmt.Errorf("cleanup failed")
		}
		cleanups.Add(1)
		if attempt.EipAllocationID != nil {
			fake.mu.Lock()
			fake.allocated--
			fake.mu.Unlock()
		}
		attempt.State = controller.Ec2RecordStateCleanedUp
		attempt.InstanceTerminated = true
		return attempt.Save(root)
	}
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), c)
	defer func() { s.stop() }()
	s.ensureImdsWatcher("spot", oldOp)
	f.waitProbe(t)
	f.responses <- 0
	load := func() *core.Ec2HostReplacementRecord {
		row, err := store.LoadEc2HostReplacement("spot")
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	waitPhase := func(phase core.Ec2HostReplacementPhase) {
		t.Helper()
		pollDaemonTest(t, 8*time.Second, string(phase), func() bool { row := load(); return row != nil && row.Phase == phase })
	}
	checks := func() int { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.confirmAttempts }
	pollDaemonTest(t, 8*time.Second, "live host check", func() bool { return checks() > 0 })
	before := flushes.Load()
	pollDaemonTest(t, 3*time.Second, "continued flush", func() bool { return flushes.Load() > before })
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if ec2ConfiguredOperations(cfg, f.root)[oldOp] != "spot" {
		t.Fatal("early swap")
	}
	release, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
	if err != nil {
		t.Fatal(err)
	}
	release()
	old, found, err = controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found || old.InstanceTerminated || old.ReplacementTombstone {
		t.Fatalf("old host %+v %v", old, err)
	}
	fake.mu.Lock()
	released := fake.released
	fake.mu.Unlock()
	if released {
		t.Fatal("released live EIP")
	}
	row := load()
	if mode == "cap" {
		if row.Phase != core.Ec2ReplacementPhaseCompleted || steps.Load() != 0 {
			t.Fatal(row)
		}
	} else {
		if row.Phase != core.Ec2ReplacementPhasePreprovisioning {
			t.Fatal(row)
		}
		switch mode {
		case "exhausted":
			if row.CurrentAttemptIndex != 1 || row.CurrentAttemptOperation != nil || cleanups.Load() != 1 {
				t.Fatal(row)
			}
		case "quota":
			if row.CurrentAttemptDisposition == nil || *row.CurrentAttemptDisposition != core.Ec2AttemptDispositionEipDeferred {
				t.Fatal(row)
			}
		default:
			if row.CompletedNewOperation == nil || launches.Load() != 1 {
				t.Fatal(row)
			}
		}
	}
	switch mode {
	case "auth", "manual", "shutting":
		fake.mu.Lock()
		fake.verdict = mode
		n := fake.confirmAttempts
		fake.mu.Unlock()
		expired.Store(true)
		s.wakes.wake("spot", true)
		pollDaemonTest(t, 5*time.Second, "AWS recheck", func() bool { return checks() > n })
		if mode != "shutting" {
			waitPhase(core.Ec2ReplacementPhaseCancelled)
			if cleanups.Load() != 1 || !s.claimEIPDeps().isSuppressed(oldOp) {
				t.Fatal("unconfirmed loss was not cancelled")
			}
			old, _, err := controller.LoadEc2Record(f.root, oldOp)
			if err != nil || old.InstanceTerminated || old.ReplacementTombstone {
				t.Fatalf("incorrect tombstone %+v %v", old, err)
			}
			return
		}
		fake.mu.Lock()
		fake.verdict = ""
		fake.mu.Unlock()
	case "restart":
		s.stop()
		n, flush := checks(), flushes.Load()
		s = newEc2ReplacementServiceWithConfig(r, t.Context(), c)
		if err := s.runStartupRecovery(t.Context()); err != nil {
			t.Fatal(err)
		}
		pollDaemonTest(t, 5*time.Second, "restart", func() bool { return checks() > n && flushes.Load() > flush })
	case "false", "destroy", "cleanup-error":
		if mode == "destroy" {
			old.DestroyRequested = true
			if err := old.Save(f.root); err != nil {
				t.Fatal(err)
			}
		} else {
			expired.Store(true)
		}
		s.wakes.wake("spot", true)
		if mode == "cleanup-error" {
			waitPhase(core.Ec2ReplacementPhasePaused)
			paused := load()
			if paused.LastError == nil || !strings.Contains(*paused.LastError, "mj ec2 destroy "+*row.CompletedNewOperation+" --region us-east-1") {
				t.Fatal(paused)
			}
			if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
				t.Fatal(err)
			}
			release, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
			if err != nil {
				t.Fatal(err)
			}
			release()
			n := flushes.Load()
			pollDaemonTest(t, 3*time.Second, "flush after cleanup failure", func() bool { return flushes.Load() > n })
			return
		}
		waitPhase(core.Ec2ReplacementPhasePreprovisionAborted)
		pollDaemonTest(t, 3*time.Second, "clear notice", func() bool { return !s.isInterruptionNoticed(oldOp) && !s.hasPreprovisionNotice(oldOp) })
		if cleanups.Load() != 1 {
			t.Fatal("attempt leaked")
		}
		if mode == "destroy" {
			return
		}
		if len(load().ReapTimestamps) != 1 {
			t.Fatal("lost reap history")
		}
	}
	fake.mu.Lock()
	fake.running = false
	fake.mu.Unlock()
	s.wakes.wake("spot", true)
	if mode == "cap" {
		waitPhase(core.Ec2ReplacementPhasePaused)
	} else {
		waitPhase(core.Ec2ReplacementPhaseCompleted)
		final := load()
		if final.ResumedSessions["session"] != "resumed" {
			t.Fatal("missing resume", final)
		}
		if mode == "false" {
			if launches.Load() != 2 || len(final.ReapTimestamps) != 2 {
				t.Fatal(final)
			}
		} else if launches.Load() != 1 || row.CurrentAttemptOperation != nil && *final.CompletedNewOperation != *row.CurrentAttemptOperation {
			t.Fatal(final)
		}
		if (mode == "ready" || mode == "restart") && steps.Load() != 1 {
			t.Fatal("re-provisioned ready host")
		}
		if mode == "quota" && steps.Load() != 2 {
			t.Fatal("did not finish deferred allocation")
		}
		cfg, err := core.ConfigLoad()
		if err != nil || ec2ConfiguredOperations(cfg, f.root)[*final.CompletedNewOperation] != "spot" {
			t.Fatalf("swap %v", err)
		}
	}
	session, err := store.ReadDurableSessionRecord("session")
	if err != nil || session == nil || session.Target != nil {
		t.Fatalf("unfenced session %+v %v", session, err)
	}
}
