package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementPreprovision(t *testing.T) {
	for _, mode := range []string{"zero-mirror-handoff", "terminated-pause", "destroyed-pause", "deleted", "deferred-loss", "speculative-failure", "cleanup-before-cas", "blocked", "uncertain", "reclaimed", "ready", "quota", "restart", "false", "destroy", "cap", "exhausted", "cleanup-error", "auth", "manual", "shutting"} {
		t.Run(mode, func(t *testing.T) { testEc2Preprovision(t, mode) })
	}
}
func testEc2Preprovision(t *testing.T, mode string) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	reclaimed := mode == "reclaimed" || mode == "deferred-loss"
	retry := reclaimed || mode == "speculative-failure"
	cleanupFailure := mode == "cleanup-error" || mode == "terminated-pause" || mode == "destroyed-pause"
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	id := "i-old"
	old.InstanceID = &id
	old.Region = "us-east-1"
	old.LaunchSpec.Zones = []string{"us-east-1a"}
	if retry {
		old.LaunchSpec.Zones = append(old.LaunchSpec.Zones, "us-east-1b")
	}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	f.session.TargetRuntime.Kind = core.LocatorKindName(f.session.Target)
	if mode != "zero-mirror-handoff" {
		mirror := int64(1)
		f.session.PublishedMirrorAtMs = &mirror
	}
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	if mode != "zero-mirror-handoff" {
		if _, err := store.PublishGeneration("session", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
			t.Fatal(err)
		}
	}
	r := testRuntimeStateFollowingStore(t)
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: true, allocated: 4}
	if mode == "quota" || mode == "deferred-loss" {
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
	if mode == "cleanup-error" {
		c.preprovisionConfirmPollInterval = 100 * time.Millisecond
	}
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
	blocked := make(chan struct{})
	unblock := make(chan struct{})
	c.provisionLocked = func(ctx context.Context, root string, cloud *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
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
		if (mode == "blocked" || mode == "zero-mirror-handoff") && opts.DeferEipOnLimit {
			close(blocked)
			select {
			case <-unblock:
			case <-ctx.Done():
				return *attempt, ctx.Err()
			}
		}
		if mode == "uncertain" {
			attempt.EipAllocationPending = true
			if err := attempt.Save(root); err != nil {
				return *attempt, err
			}
			return *attempt, controller.ErrEc2ProvisionUncertainEmpty
		}
		if mode == "speculative-failure" && opts.DeferEipOnLimit {
			return *attempt, controller.ErrEc2ProvisionPostLaunch
		}
		if retry && !opts.DeferEipOnLimit && opts.Zone != "us-east-1b" {
			return *attempt, fmt.Errorf("wrong placement %s", opts.Zone)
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
	var interrupted atomic.Bool
	c.cleanupLocked = func(ctx context.Context, root, _ string, _ *controller.Ec2Cloud, attempt *controller.Ec2Record) error {
		if mode == "speculative-failure" && !interrupted.Swap(true) {
			close(blocked)
			<-ctx.Done()
			return ctx.Err()
		}
		if attempt.Operation == oldOp || cleanupFailure {
			return fmt.Errorf("cleanup failed")
		}
		cleanups.Add(1)
		if attempt.EipAllocationID != nil {
			fake.mu.Lock()
			fake.allocated--
			fake.mu.Unlock()
		}
		if err := os.RemoveAll(filepath.Join(root, attempt.Operation)); err != nil {
			return err
		}
		if mode == "cleanup-before-cas" && !interrupted.Swap(true) {
			close(blocked)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), c)
	defer func() { s.stop() }()
	s.ensureImdsWatcher(oldOp)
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
		// Recovery can cross several phases and write multiple times per
		// phase. Windows CI has taken 1–1.5s per SQLite write (#2680).
		var last core.Ec2HostReplacementPhase
		pollDaemonTest(t, 30*time.Second, string(phase), func() bool {
			row := load()
			if row == nil {
				return false
			}
			if row.Phase != last {
				last = row.Phase
				t.Logf("replacement reached %s", last)
			}
			return last == phase
		})
	}
	checks := func() int { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.confirmAttempts }
	if mode == "blocked" || mode == "zero-mirror-handoff" || mode == "speculative-failure" {
		select {
		case <-blocked:
		case <-time.After(8 * time.Second):
			t.Fatal("bootstrap did not start")
		}
	} else if mode == "cap" {
		pollDaemonTest(t, 8*time.Second, "live host check", func() bool { return checks() > 0 })
	} else {
		pollDaemonTest(t, 8*time.Second, "standby settled", func() bool {
			if checks() < 2 {
				return false
			}
			r := load()
			if r == nil || r.Phase != core.Ec2ReplacementPhasePreprovisioning {
				return false
			}
			switch mode {
			case "uncertain":
				return r.CurrentAttemptDisposition != nil && *r.CurrentAttemptDisposition == core.Ec2AttemptDispositionPreprovisionPaused
			case "exhausted":
				return r.CurrentAttemptIndex == 1 && r.CurrentAttemptOperation == nil
			case "quota", "deferred-loss":
				return r.CurrentAttemptDisposition != nil && *r.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred
			default:
				return r.CompletedNewOperation != nil
			}
		})
	}
	before := flushes.Load()
	pollDaemonTest(t, 3*time.Second, "continued flush", func() bool { return flushes.Load() > before })
	cfg, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if binding, ok := cfg.Ec2ManagedBinding("spot", f.root); !ok || binding.Operation != oldOp {
		t.Fatal("early swap")
	}
	checkStandby := func() {
		// The spend cap prevents a speculative claim.
		if mode == "cap" {
			release, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
			if err != nil {
				t.Fatal(err)
			}
			release()
			return
		}
		_, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
		checkEc2Refusal(t, err, true)
		if withOwner(r, func(o *runtimeStateOwner) bool { return o.sessionOnDeadEc2Host("session") }) {
			t.Fatal("live host marked dead")
		}
	}
	checkStandby()
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkStandby()
	waitAdmission := func() {
		pollDaemonTest(t, 3*time.Second, "admission reopened", func() bool {
			release, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
			if err != nil {
				return false
			}
			release()
			return true
		})
	}
	old, found, err = controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found || old.InstanceTerminated {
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
		case "blocked", "zero-mirror-handoff", "speculative-failure":
			if row.CompletedNewOperation != nil {
				t.Fatal("unexpected ready host")
			}
		case "uncertain":
			if row.CurrentAttemptDisposition == nil || *row.CurrentAttemptDisposition != core.Ec2AttemptDispositionPreprovisionPaused || row.LastError == nil {
				t.Fatal(row)
			}
		case "exhausted":
			if row.CurrentAttemptIndex != 1 || row.CurrentAttemptOperation != nil || cleanups.Load() != 1 {
				t.Fatal(row)
			}
		case "quota", "deferred-loss":
			if row.CurrentAttemptDisposition == nil || *row.CurrentAttemptDisposition != core.Ec2AttemptDispositionEipDeferred {
				t.Fatal(row)
			}
		default:
			if row.CompletedNewOperation == nil || launches.Load() != 1 {
				t.Fatal(row)
			}
		}
	}
	restart := func() {
		s = newEc2ReplacementServiceWithConfig(r, t.Context(), c)
		if err := s.runStartupRecovery(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	switch mode {
	case "auth", "manual", "shutting":
		fake.mu.Lock()
		fake.verdict = mode
		n := fake.confirmAttempts
		fake.mu.Unlock()
		expired.Store(true)
		s.wakes.wake(oldOp, true)
		pollDaemonTest(t, 5*time.Second, "AWS recheck", func() bool { return checks() > n })
		if mode == "manual" {
			waitPhase(core.Ec2ReplacementPhaseCancelled)
			waitAdmission()
			if cleanups.Load() != 1 || !s.claimEIPDeps().isSuppressed(oldOp) {
				t.Fatal("unconfirmed loss was not cancelled")
			}
			old, _, err := controller.LoadEc2Record(f.root, oldOp)
			if err != nil || old.InstanceTerminated {
				t.Fatalf("incorrect termination record %+v %v", old, err)
			}
			return
		}
		if mode == "auth" {
			waitPhase(core.Ec2ReplacementPhasePreprovisionAborted)
			waitAdmission()
			if cleanups.Load() != 1 || !s.claimEIPDeps().isSuppressed(oldOp) {
				t.Fatal("auth failure was not aborted and suppressed")
			}
			old, _, err := controller.LoadEc2Record(f.root, oldOp)
			if err != nil || old.InstanceTerminated {
				t.Fatalf("incorrect termination record %+v %v", old, err)
			}
			s.stop()
			fake.mu.Lock()
			fake.running = false
			fake.verdict = ""
			fake.mu.Unlock()
			restart()
			s.wakes.wake(oldOp, true)
			waitPhase(core.Ec2ReplacementPhaseCompleted)
			if final := load(); final.ResumedSessions["session"] != "resumed" || launches.Load() != 2 {
				t.Fatalf("auth recovery after restart failed: launches=%d final=%+v", launches.Load(), final)
			}
			return
		}
		fake.mu.Lock()
		fake.verdict = ""
		fake.mu.Unlock()
	case "restart":
		s.stop()
		n, flush := checks(), flushes.Load()
		restart()
		pollDaemonTest(t, 5*time.Second, "restart", func() bool { return checks() > n && flushes.Load() > flush })
	case "false", "destroy", "deleted", "cleanup-error", "terminated-pause", "destroyed-pause", "cleanup-before-cas":
		if mode == "destroy" || mode == "deleted" {
			old.DestroyRequested = true
			old.InstanceTerminated = true
			resumeMust(t, old.Save(f.root))
			resumeMust(t, controller.RecordEc2HostTermination(old))
			if mode == "deleted" {
				resumeMust(t, os.RemoveAll(filepath.Join(f.root, oldOp)))
			}
		} else {
			expired.Store(true)
		}
		s.wakes.wake(oldOp, true)
		if mode == "cleanup-before-cas" {
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("cleanup did not start")
			}
			s.stop()
			pending := load()
			if _, err := os.Stat(filepath.Join(f.root, *row.CurrentAttemptOperation)); !os.IsNotExist(err) || pending.Phase != core.Ec2ReplacementPhasePreprovisioning || pending.CurrentAttemptOperation == nil || *pending.CurrentAttemptOperation != *row.CurrentAttemptOperation {
				t.Fatalf("expected directory removed before CAS: %+v %v", pending, err)
			}
			expired.Store(false)
			restart()
		}
		if cleanupFailure {
			waitPhase(core.Ec2ReplacementPhasePaused)
			waitAdmission()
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
			if mode == "terminated-pause" || mode == "destroyed-pause" {
				if !paused.PausedBeforeFencing() {
					t.Fatal("lost fence marker")
				}
				s.stop()
				old.InstanceTerminated = true
				resumeMust(t, controller.RecordEc2HostTermination(old))
				if mode == "destroyed-pause" {
					old.DestroyRequested = true
					resumeMust(t, old.Save(f.root))
					for _, deleted := range []bool{false, true} {
						if deleted {
							resumeMust(t, os.RemoveAll(filepath.Join(f.root, oldOp)))
						}
						next, _, err := s.recheckPausedStandby(t.Context(), *paused)
						if err != nil || !next.PausedBeforeFencing() || !load().PausedBeforeFencing() {
							t.Fatalf("manual destroy (deleted=%v) fenced standby: %+v %v", deleted, next, err)
						}
					}
					return
				}
				resumeMust(t, old.Save(f.root))
				break
			}
			fake.mu.Lock()
			fake.verdict = "shutting"
			previous := fake.confirmAttempts
			fake.mu.Unlock()
			s.wakes.wake(oldOp, true)
			pollDaemonTest(t, 5*time.Second, "shutting down recheck", func() bool { return checks() > previous })
			break
		}
		waitPhase(core.Ec2ReplacementPhasePreprovisionAborted)
		pollDaemonTest(t, 3*time.Second, "clear notice", func() bool { return !s.isInterruptionNoticed(oldOp) && !s.hasPreprovisionNotice(oldOp) })
		if cleanups.Load() != 1 {
			t.Fatal("attempt leaked")
		}
		aborted := load()
		if aborted.CompletedNewOperation != nil || aborted.CurrentAttemptOperation != nil || aborted.CurrentAttemptDisposition != nil {
			t.Fatalf("stale attempt %+v", aborted)
		}
		pollDaemonTest(t, 3*time.Second, "remove cleaned attempt", func() bool {
			_, err := os.Stat(filepath.Join(f.root, *row.CurrentAttemptOperation))
			return os.IsNotExist(err)
		})
		if mode == "destroy" || mode == "deleted" || mode == "cleanup-before-cas" {
			return
		}
		if len(load().ReapTimestamps) != 1 {
			t.Fatal("lost reap history")
		}
	}
	fake.mu.Lock()
	fake.running = false
	fake.verdict = ""
	fake.reclaimed = reclaimed
	fake.mu.Unlock()
	if mode == "terminated-pause" {
		fake.mu.Lock()
		fake.verdict = "manual" // A second AWS check would now refuse recovery.
		fake.mu.Unlock()
		restart()
	} else if mode == "blocked" || mode == "zero-mirror-handoff" || mode == "speculative-failure" {
		r.setEc2ReplacementService(s)
		defer r.setEc2ReplacementService(nil)
		r.NotifySessionUnreachable("session")
		if mode == "zero-mirror-handoff" {
			pollDaemonTest(t, 5*time.Second, "zero-mirror fence before bootstrap returns", func() bool {
				session, err := store.ReadDurableSessionRecord("session")
				return err == nil && session != nil && session.State == core.SessionStateLost && session.Target == nil
			})
			if len(load().SessionsToResume) != 0 {
				t.Fatal("unexpected auto-resume candidate without mirror")
			}
			s.stop()
			r.clearEc2OperationDeadAfterReload(*cfg.Machines["spot"].(core.MachineSsh).SSH.IdentityFile)
			if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
				t.Fatal(err)
			}
			restart()
		} else {
			pollDaemonTest(t, 5*time.Second, "fence before bootstrap returns", func() bool {
				next := load()
				return next.Phase == core.Ec2ReplacementPhasePreprovisioning && len(next.SessionsToResume) == 1
			})
			session, err := store.ReadDurableSessionRecord("session")
			if err != nil || session == nil || session.State != core.SessionStateError || session.Target != nil {
				t.Fatalf("session %+v %v", session, err)
			}
			if release, err := r.acquireEc2AdmissionGuard(&cfg, "spot"); err == nil {
				release()
				t.Fatal("dead host admitted during bootstrap")
			}
			r.clearEc2OperationDeadAfterReload(*cfg.Machines["spot"].(core.MachineSsh).SSH.IdentityFile)
			if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
				t.Fatal(err)
			}
			if release, err := r.acquireEc2AdmissionGuard(&cfg, "spot"); err == nil {
				release()
				t.Fatal("dead host admitted after restart")
			}
			if mode == "speculative-failure" {
				s.stop()
				saved := load()
				if saved.CurrentAttemptDisposition == nil || *saved.CurrentAttemptDisposition != core.Ec2AttemptRefusedCleaning {
					t.Fatalf("failed standby cannot advance %+v", saved)
				}
				restart()
			} else {
				close(unblock)
			}
		}
	} else if !cleanupFailure {
		s.wakes.wake(oldOp, true)
	}
	if mode == "uncertain" || cleanupFailure {
		pollDaemonTest(t, 8*time.Second, "fenced pause", func() bool {
			next := load()
			return next.Phase == core.Ec2ReplacementPhasePaused && len(next.SessionsToResume) == 1
		})
		final := load()
		fake.mu.Lock()
		released := fake.released
		fake.mu.Unlock()
		if final.CurrentAttemptDisposition != nil || final.CurrentAttemptOperation == nil || *final.CurrentAttemptOperation != *row.CurrentAttemptOperation || !released || launches.Load() != 1 || steps.Load() != 1 || final.LastError == nil || !strings.Contains(*final.LastError, "mj ec2 destroy "+*row.CurrentAttemptOperation+" --region us-east-1") {
			t.Fatal(final)
		}
	} else if mode == "cap" {
		waitPhase(core.Ec2ReplacementPhasePaused)
	} else {
		waitPhase(core.Ec2ReplacementPhaseCompleted)
		final := load()
		if mode == "zero-mirror-handoff" {
			if len(final.ResumedSessions) != 0 || steps.Load() != 2 {
				t.Fatalf("unexpected zero-mirror restart steps=%d final=%+v", steps.Load(), final)
			}
		} else if final.ResumedSessions["session"] != "resumed" {
			t.Fatal("missing resume", final)
		}
		if retry {
			if launches.Load() != 2 || cleanups.Load() != 1 || *final.CompletedNewOperation == *row.CurrentAttemptOperation {
				t.Fatal(final)
			}
		} else if mode == "false" {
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
		if binding, ok := cfg.Ec2ManagedBinding("spot", f.root); err != nil || !ok || binding.Operation != *final.CompletedNewOperation {
			t.Fatalf("swap %v", err)
		}
	}
	session, err := store.ReadDurableSessionRecord("session")
	if err != nil || session == nil || session.Target != nil {
		t.Fatalf("unfenced session %+v %v", session, err)
	}
}

func TestEc2PreprovisionDropsManuallyDestroyedAttempt(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	row, d, exec := ec2ProvisionFixture(t)
	old, _, err := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
	resumeMust(t, err)
	id := "i-old"
	old.InstanceID = &id
	resumeMust(t, old.Save(d.recordsRoot))
	exec.responses["describe-instances"] = `{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"running"}}]}]}`
	op := strings.Repeat("d", 32)
	_, err = controller.Ec2PrepareInertAttemptLocked(d.recordsRoot, op, row.TargetName, row.Region, row.Account, nil, "job:0", old.LaunchSpec)
	resumeMust(t, err)
	row, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(next *core.Ec2HostReplacementRecord) error {
		next.Phase = core.Ec2ReplacementPhasePreprovisioning
		disp := core.Ec2AttemptLaunching
		next.CurrentAttemptDisposition = &disp
		next.CurrentAttemptOperation = &op
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("claim attempt: %v", err)
	}
	cloud := controller.NewEc2Cloud(&row.Region, nil, exec)
	resumeMust(t, controller.Ec2Destroy(t.Context(), d.recordsRoot, d.configPath, op, cloud))
	d.cloudFactory = func(context.Context, core.Ec2HostReplacementRecord) *controller.Ec2Cloud { return cloud }
	d.nowFunc = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC) }
	svc := newEc2ReplacementServiceWithConfig(testRuntimeState(t), t.Context(), ec2ReplacementServiceConfig{recordsRoot: d.recordsRoot, configPath: d.configPath})
	defer svc.stop()
	next, _, err := svc.runEc2ReplacementPreprovisionPhase(t.Context(), row, d)
	if err != nil || next.Phase != core.Ec2ReplacementPhasePreprovisionAborted || next.CurrentAttemptOperation != nil || next.CurrentAttemptDisposition != nil || next.LastError != nil {
		t.Fatalf("destroyed standby: %+v %v", next, err)
	}
	if _, err := os.Stat(filepath.Join(d.recordsRoot, op)); !os.IsNotExist(err) {
		t.Fatalf("destroyed standby remains: %v", err)
	}
}

func TestEc2PreprovisionAbortRacePreservesConfirmedLoss(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old"
	old.InstanceID = &oldID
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
	ec2ReplacementAWSFixture(t, fake)

	start := time.Now().UTC()
	stamp := start.Format(time.RFC3339Nano)
	row := core.Ec2HostReplacementRecord{
		TargetName:    "spot",
		ReplacementID: "rep-race",
		OldOperation:  oldOp,
		OldInstanceID: oldID,
		Region:        "us-east-1",
		Account:       old.Account,
		Phase:         core.Ec2ReplacementPhasePreprovisioning,
		StartedAt:     stamp,
		UpdatedAt:     stamp,
		Placements:    []core.Ec2PlacementAttempt{{Zone: "us-east-1a", InstanceType: "c7i.large"}},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	provisionStarted := make(chan struct{})
	releaseProvision := make(chan struct{})
	var destroyedOp atomic.Value
	var cleanups, launches atomic.Int32
	c := f.config()
	c.nowFunc = func() time.Time { return start }
	c.triggerLiveSync = func(context.Context, string, string) bool { return true }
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
	c.cleanupLocked = func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record) error {
		cleanups.Add(1)
		if rec.EipAllocationID != nil {
			fake.mu.Lock()
			fake.allocated--
			fake.mu.Unlock()
		}
		return os.RemoveAll(filepath.Join(root, rec.Operation))
	}
	c.provisionLocked = func(ctx context.Context, root string, cloud *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
		rec, ok, err := controller.LoadEc2Record(root, opts.OperationID)
		if err != nil || !ok {
			return controller.Ec2Record{}, fmt.Errorf("missing attempt: %v", err)
		}
		n := launches.Add(1)
		if rec.InstanceID == nil {
			instance := fmt.Sprintf("i-standby-%d", n)
			rec.InstanceID = &instance
			rec.State = controller.Ec2RecordStateActive
			rec.LaunchAcknowledged = true
			if err := rec.Save(root); err != nil {
				return *rec, err
			}
		}
		if n == 1 {
			destroyedOp.Store(opts.OperationID)
			close(provisionStarted)
			select {
			case <-releaseProvision:
			case <-ctx.Done():
				return *rec, ctx.Err()
			}
			// Simulate the operator destroying the standby while Spot loss was
			// confirmed concurrently during bootstrap.
			rec.DestroyRequested = true
			if err := rec.Save(root); err != nil {
				return *rec, err
			}
			platform := "linux/amd64"
			rec.Platform = &platform
			rec.HostReady = true
			return *rec, rec.Save(root)
		}
		if _, _, err := controller.Ec2AllocateAddressLocked(cloud, rec, root); err != nil {
			return *rec, err
		}
		platform := "linux/amd64"
		rec.Platform = &platform
		rec.HostReady = true
		return *rec, rec.Save(root)
	}

	s := newEc2ReplacementServiceWithConfig(r, t.Context(), c)
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-provisionStarted:
	case <-time.After(8 * time.Second):
		t.Fatal("standby provision did not start")
	}
	fake.mu.Lock()
	fake.running = false
	fake.mu.Unlock()
	r.NotifySessionUnreachable("session")
	load := func() *core.Ec2HostReplacementRecord {
		got, err := store.LoadEc2HostReplacement("spot")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	pollDaemonTest(t, 5*time.Second, "monitor fences session during standby bootstrap", func() bool {
		got := load()
		return got != nil && got.Phase == core.Ec2ReplacementPhasePreprovisioning && len(got.SessionsToResume) == 1
	})
	close(releaseProvision)
	pollDaemonTest(t, 8*time.Second, "replacement completes after abort race", func() bool {
		got := load()
		return got != nil && got.Phase == core.Ec2ReplacementPhaseCompleted
	})
	final := load()
	if final.ResumedSessions["session"] != "resumed" || launches.Load() != 2 || cleanups.Load() < 1 {
		t.Fatalf("unexpected final state: launches=%d cleanups=%d final=%+v", launches.Load(), cleanups.Load(), final)
	}
	if op, _ := destroyedOp.Load().(string); op == "" {
		t.Fatal("missing destroyed standby operation")
	} else if _, err := os.Stat(filepath.Join(f.root, op)); !os.IsNotExist(err) {
		t.Fatalf("cleaned destroyed standby dir remained: %v", err)
	}
}

func TestEc2PreprovisionConfigChangeSettlesConfirmedLoss(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old"
	old.InstanceID = &oldID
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
	ec2ReplacementAWSFixture(t, fake)

	start := time.Now().UTC()
	stamp := start.Format(time.RFC3339Nano)
	standbyOp := "dddddddddddddddddddddddddddddddd"
	job := "rep-cfg:0"
	attempt, err := controller.Ec2PrepareInertAttemptLocked(f.root, standbyOp, "spot", "us-east-1", old.Account, nil, job, old.LaunchSpec)
	if err != nil {
		t.Fatal(err)
	}
	standbyID := "i-standby-cfg"
	attempt.InstanceID = &standbyID
	attempt.State = controller.Ec2RecordStateActive
	attempt.LaunchAcknowledged = true
	if err := attempt.Save(f.root); err != nil {
		t.Fatal(err)
	}
	ready := core.Ec2AttemptReady
	row := core.Ec2HostReplacementRecord{
		TargetName:                "spot",
		ReplacementID:             "rep-cfg",
		OldOperation:              oldOp,
		OldInstanceID:             oldID,
		Region:                    "us-east-1",
		Account:                   old.Account,
		Phase:                     core.Ec2ReplacementPhasePreprovisioning,
		StartedAt:                 stamp,
		UpdatedAt:                 stamp,
		CurrentAttemptIndex:       0,
		CurrentAttemptOperation:   &standbyOp,
		CompletedNewOperation:     &standbyOp,
		CurrentAttemptDisposition: &ready,
		Placements:                []core.Ec2PlacementAttempt{{Zone: "us-east-1a", InstanceType: "c7i.large"}},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// Fence one session into SessionsToResume during Preprovisioning, leave a
	// second session still unfenced (as when config changes mid-fencing), then
	// disable the target before the next phase transition.
	key := filepath.Join(f.root, oldOp, "id_ed25519")
	if _, err := r.fenceConfirmedDeadEc2Host(t.Context(), row, key); err != nil {
		t.Fatalf("fence: %v", err)
	}
	fenced, err := store.ReadDurableSessionRecord("session")
	if err != nil || fenced == nil || fenced.State != core.SessionStateError {
		t.Fatalf("fenced session: %+v %v", fenced, err)
	}
	second := f.session
	second.ID = "session-2"
	second.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session-2"}
	second.TargetRuntime.Kind = core.LocatorKindName(second.Target)
	if err := store.SaveSession(&second); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration("session-2", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DisabledTargets == nil {
		cfg.DisabledTargets = map[string]struct{}{}
	}
	cfg.DisabledTargets["spot"] = struct{}{}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	var cleanups atomic.Int32
	c := f.config()
	c.nowFunc = func() time.Time { return start }
	c.executorFactory = func(context.Context) core.CommandExecutor { return fake }
	c.cleanupLocked = func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record) error {
		cleanups.Add(1)
		return os.RemoveAll(filepath.Join(root, rec.Operation))
	}
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), c)
	defer s.stop()
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, 8*time.Second, "config change settles confirmed loss to cancelled", func() bool {
		got, err := store.LoadEc2HostReplacement("spot")
		return err == nil && got != nil && got.Phase == core.Ec2ReplacementPhaseCancelled
	})
	final, err := store.LoadEc2HostReplacement("spot")
	if err != nil || final == nil {
		t.Fatalf("load final row: %+v err=%v", final, err)
	}
	if cleanups.Load() != 1 {
		t.Fatalf("expected standby cleanup, got %d", cleanups.Load())
	}
	if _, err := os.Stat(filepath.Join(f.root, standbyOp)); !os.IsNotExist(err) {
		t.Fatalf("cleaned standby dir remained: %v", err)
	}
	// Fencing must finish every remaining session and write the old termination record
	// before ReleasingOldEIP settles the config change to Cancelled.
	fenced2, err := store.ReadDurableSessionRecord("session-2")
	if err != nil || fenced2 == nil || fenced2.State != core.SessionStateError || fenced2.Target != nil {
		t.Fatalf("second session was not fenced before cancel: %+v err=%v", fenced2, err)
	}
	if len(final.SessionsToResume) != 2 {
		t.Fatalf("expected both fenced sessions in SessionsToResume, got %+v", final.SessionsToResume)
	}
	if dead, err := store.IsEc2OperationTerminated(oldOp); err != nil || !dead {
		t.Fatalf("missing termination proof: %v", err)
	}
	oldAfter, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found || !oldAfter.InstanceTerminated {
		t.Fatalf("old host missing termination record after cancel: %+v found=%v err=%v", oldAfter, found, err)
	}
	if ec2StoppedBeforeConfirmation(final, oldAfter) {
		t.Fatal("confirmed cancelled replacement must not look stopped before confirmation")
	}
	inFlight, err := store.ListInFlightEc2HostReplacements()
	if err != nil || len(inFlight) != 0 {
		t.Fatalf("stale in-flight replacement after cancel: %+v err=%v", inFlight, err)
	}
	// A new host operation on the same target name must be able to claim cleanly.
	nextRow := core.Ec2HostReplacementRecord{
		TargetName:    "spot",
		ReplacementID: "rep-new-host",
		OldOperation:  "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		OldInstanceID: "i-newer",
		Region:        "us-east-1",
		Account:       old.Account,
		Phase:         core.Ec2ReplacementPhaseFencing,
		StartedAt:     stamp,
		UpdatedAt:     stamp,
	}
	if _, claimed, err := store.ClaimEc2HostReplacement(nextRow); err != nil || !claimed {
		t.Fatalf("new operation blocked from claiming target after cancel: claimed=%v err=%v", claimed, err)
	}
}

func TestEc2PreprovisionLaunchingReadyStandbyReclaimAdvancesPlacement(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old"
	old.InstanceID = &oldID
	old.Region = "us-east-1"
	old.InstanceTerminated = true
	resumeMust(t, controller.RecordEc2HostTermination(old))
	old.LaunchSpec.Zones = []string{"us-east-1a", "us-east-1b"}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	standbyOp := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	job := "rep-launch-ready:0"
	attempt, err := controller.Ec2PrepareInertAttemptLocked(f.root, standbyOp, "spot", "us-east-1", old.Account, nil, job, old.LaunchSpec)
	if err != nil {
		t.Fatal(err)
	}
	standbyID := "i-new-1"
	platform := "linux/amd64"
	attempt.InstanceID = &standbyID
	attempt.State = controller.Ec2RecordStateActive
	attempt.LaunchAcknowledged = true
	attempt.Platform = &platform
	attempt.HostReady = true
	if err := attempt.Save(f.root); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	launching := core.Ec2AttemptLaunching
	row := core.Ec2HostReplacementRecord{
		TargetName:                "spot",
		ReplacementID:             "rep-launch-ready",
		OldOperation:              oldOp,
		OldInstanceID:             oldID,
		Region:                    "us-east-1",
		Account:                   old.Account,
		Phase:                     core.Ec2ReplacementPhaseProvisioning,
		StartedAt:                 stamp,
		UpdatedAt:                 stamp,
		CurrentAttemptIndex:       0,
		CurrentAttemptOperation:   &standbyOp,
		CurrentAttemptDisposition: &launching,
		Placements: []core.Ec2PlacementAttempt{
			{Zone: "us-east-1a", InstanceType: "c7i.large"},
			{Zone: "us-east-1b", InstanceType: "c7i.large"},
		},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: false, reclaimed: true, allocated: 4}
	ec2ReplacementAWSFixture(t, fake)
	r := testRuntimeStateFollowingStore(t)
	var cleaned, launched atomic.Int32
	pd := ec2ProvisionDeps{
		recordsRoot: f.root,
		configPath:  core.ConfigPath(),
		cloudFactory: func(ctx context.Context, row core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&row.Region, row.AwsProfile, fake)
		},
		executorFactory: func(context.Context) core.CommandExecutor { return fake },
		cleanupLocked: func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record) error {
			// By the time cleanup runs, SQLite must already record RefusedCleaning
			// so any crash before or during cleanup retries cleanup instead of cancelling.
			saved, err := store.LoadEc2HostReplacement("spot")
			if err != nil || saved == nil || saved.CurrentAttemptDisposition == nil || *saved.CurrentAttemptDisposition != core.Ec2AttemptRefusedCleaning {
				return fmt.Errorf("expected RefusedCleaning persisted before cleanup, got %+v err=%v", saved, err)
			}
			if !rec.HostReady || rec.InstanceTerminated {
				return fmt.Errorf("expected standby record untouched before cleanup: %+v", rec)
			}
			cleaned.Add(1)
			return os.RemoveAll(filepath.Join(root, rec.Operation))
		},
		provisionLocked: func(_ context.Context, root string, _ *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			if opts.Zone != "us-east-1b" {
				return controller.Ec2Record{}, fmt.Errorf("expected second placement us-east-1b, got %s", opts.Zone)
			}
			rec, ok, err := controller.LoadEc2Record(root, opts.OperationID)
			if err != nil || !ok {
				return controller.Ec2Record{}, fmt.Errorf("missing attempt: %v", err)
			}
			id := fmt.Sprintf("i-fresh-%d", launched.Add(1))
			rec.InstanceID = &id
			rec.State = controller.Ec2RecordStateActive
			rec.LaunchAcknowledged = true
			rec.Platform = &platform
			rec.HostReady = true
			return *rec, rec.Save(root)
		},
	}
	next, cont, err := runEc2ReplacementProvisionPhase(t.Context(), r, row, pd)
	if err != nil || !cont || next.Phase != core.Ec2ReplacementPhaseSwappingTarget {
		t.Fatalf("expected SwappingTarget after reclaimed Launching+HostReady standby, got phase=%s cont=%v err=%v", next.Phase, cont, err)
	}
	if cleaned.Load() != 1 || launched.Load() != 1 || next.CurrentAttemptIndex != 1 {
		t.Fatalf("unexpected cleanup/launch counts: cleaned=%d launched=%d index=%d", cleaned.Load(), launched.Load(), next.CurrentAttemptIndex)
	}
}

func TestEc2PreprovisionStandbyAccountMismatchPausesUntouched(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old"
	old.InstanceID = &oldID
	old.Region = "us-east-1"
	old.InstanceTerminated = true
	resumeMust(t, controller.RecordEc2HostTermination(old))
	old.LaunchSpec.Zones = []string{"us-east-1a", "us-east-1b"}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	standbyOp := "ffffffffffffffffffffffffffffffff"
	job := "rep-acct-mismatch:0"
	attempt, err := controller.Ec2PrepareInertAttemptLocked(f.root, standbyOp, "spot", "us-east-1", old.Account, nil, job, old.LaunchSpec)
	if err != nil {
		t.Fatal(err)
	}
	standbyID := "i-new-1"
	platform := "linux/amd64"
	attempt.InstanceID = &standbyID
	attempt.State = controller.Ec2RecordStateActive
	attempt.LaunchAcknowledged = true
	attempt.Platform = &platform
	attempt.HostReady = true
	if err := attempt.Save(f.root); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	ready := core.Ec2AttemptReady
	row := core.Ec2HostReplacementRecord{
		TargetName:                "spot",
		ReplacementID:             "rep-acct-mismatch",
		OldOperation:              oldOp,
		OldInstanceID:             oldID,
		Region:                    "us-east-1",
		Account:                   "999999999999",
		Phase:                     core.Ec2ReplacementPhaseProvisioning,
		StartedAt:                 stamp,
		UpdatedAt:                 stamp,
		CurrentAttemptIndex:       0,
		CurrentAttemptOperation:   &standbyOp,
		CompletedNewOperation:     &standbyOp,
		CurrentAttemptDisposition: &ready,
		Placements: []core.Ec2PlacementAttempt{
			{Zone: "us-east-1a", InstanceType: "c7i.large"},
			{Zone: "us-east-1b", InstanceType: "c7i.large"},
		},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// Fake STS returns account "123", differing from row.Account "999999999999".
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: false, reclaimed: true, allocated: 4}
	ec2ReplacementAWSFixture(t, fake)
	r := testRuntimeStateFollowingStore(t)
	var cleanups, launches atomic.Int32
	pd := ec2ProvisionDeps{
		recordsRoot: f.root,
		configPath:  core.ConfigPath(),
		cloudFactory: func(ctx context.Context, row core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&row.Region, row.AwsProfile, fake)
		},
		executorFactory: func(context.Context) core.CommandExecutor { return fake },
		cleanupLocked: func(context.Context, string, string, *controller.Ec2Cloud, *controller.Ec2Record) error {
			cleanups.Add(1)
			return nil
		},
		provisionLocked: func(context.Context, string, *controller.Ec2Cloud, core.CommandExecutor, controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			launches.Add(1)
			return controller.Ec2Record{}, nil
		},
	}
	next, cont, err := runEc2ReplacementProvisionPhase(t.Context(), r, row, pd)
	if err != nil || cont || next.Phase != core.Ec2ReplacementPhasePaused {
		t.Fatalf("expected Paused on account mismatch, got phase=%s cont=%v err=%v", next.Phase, cont, err)
	}
	if next.CurrentAttemptDisposition == nil || *next.CurrentAttemptDisposition != core.Ec2AttemptReady {
		t.Fatalf("disposition modified on account mismatch: %+v", next.CurrentAttemptDisposition)
	}
	if next.CompletedNewOperation == nil || *next.CompletedNewOperation != standbyOp {
		t.Fatalf("CompletedNewOperation cleared on account mismatch: %+v", next.CompletedNewOperation)
	}
	if cleanups.Load() != 0 || launches.Load() != 0 {
		t.Fatalf("unexpected cleanup/launch on account mismatch: cleanups=%d launches=%d", cleanups.Load(), launches.Load())
	}
	recAfter, ok, err := controller.LoadEc2Record(f.root, standbyOp)
	if err != nil || !ok || !recAfter.HostReady || recAfter.InstanceTerminated {
		t.Fatalf("standby record modified on account mismatch: %+v ok=%v err=%v", recAfter, ok, err)
	}
}

func TestEc2PreprovisionDeferredStandbyHandoffReclaimAdvancesPlacement(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old"
	old.InstanceID = &oldID
	old.Region = "us-east-1"
	old.InstanceTerminated = true
	resumeMust(t, controller.RecordEc2HostTermination(old))
	old.LaunchSpec.Zones = []string{"us-east-1a", "us-east-1b"}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	standbyOp := "1234567890abcdef1234567890abcdef"
	job := "rep-def-handoff:0"
	attempt, err := controller.Ec2PrepareInertAttemptLocked(f.root, standbyOp, "spot", "us-east-1", old.Account, nil, job, old.LaunchSpec)
	if err != nil {
		t.Fatal(err)
	}
	standbyID := "i-new-1"
	attempt.InstanceID = &standbyID
	attempt.State = controller.Ec2RecordStateActive
	attempt.LaunchAcknowledged = true
	if err := attempt.Save(f.root); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	deferred := core.Ec2AttemptDispositionEipDeferred
	row := core.Ec2HostReplacementRecord{
		TargetName:                "spot",
		ReplacementID:             "rep-def-handoff",
		OldOperation:              oldOp,
		OldInstanceID:             oldID,
		Region:                    "us-east-1",
		Account:                   old.Account,
		Phase:                     core.Ec2ReplacementPhaseProvisioning,
		StartedAt:                 stamp,
		UpdatedAt:                 stamp,
		CurrentAttemptIndex:       0,
		CurrentAttemptOperation:   &standbyOp,
		CurrentAttemptDisposition: &deferred,
		Placements: []core.Ec2PlacementAttempt{
			{Zone: "us-east-1a", InstanceType: "c7i.large"},
			{Zone: "us-east-1b", InstanceType: "c7i.large"},
		},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: false, reclaimed: false, allocated: 4}
	ec2ReplacementAWSFixture(t, fake)
	r := testRuntimeStateFollowingStore(t)
	var cleanups, launches atomic.Int32
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	pd := ec2ProvisionDeps{
		recordsRoot: f.root,
		configPath:  core.ConfigPath(),
		cloudFactory: func(ctx context.Context, row core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&row.Region, row.AwsProfile, fake)
		},
		executorFactory: func(context.Context) core.CommandExecutor { return fake },
		cleanupLocked: func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record) error {
			cleanups.Add(1)
			return os.RemoveAll(filepath.Join(root, rec.Operation))
		},
		provisionLocked: func(ctx context.Context, root string, _ *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			if opts.OperationID == standbyOp {
				cancelFirst()
				return controller.Ec2Record{}, context.Canceled
			}
			if opts.Zone != "us-east-1b" {
				return controller.Ec2Record{}, fmt.Errorf("expected second placement us-east-1b, got %s", opts.Zone)
			}
			rec, ok, err := controller.LoadEc2Record(root, opts.OperationID)
			if err != nil || !ok {
				return controller.Ec2Record{}, fmt.Errorf("missing attempt: %v", err)
			}
			id := fmt.Sprintf("i-fresh-%d", launches.Add(1))
			platform := "linux/amd64"
			rec.InstanceID = &id
			rec.State = controller.Ec2RecordStateActive
			rec.LaunchAcknowledged = true
			rec.Platform = &platform
			rec.HostReady = true
			return *rec, rec.Save(root)
		},
	}
	// First run starts completing EIP on the running deferred standby, then is
	// interrupted by handoff/cancellation. Disposition must stay EipDeferred.
	if _, cont, err := runEc2ReplacementProvisionPhase(firstCtx, r, row, pd); err != nil || cont {
		t.Fatalf("expected cancelled return on handoff, got cont=%v err=%v", cont, err)
	}
	saved, err := store.LoadEc2HostReplacement("spot")
	if err != nil || saved == nil || saved.CurrentAttemptDisposition == nil || *saved.CurrentAttemptDisposition != core.Ec2AttemptDispositionEipDeferred {
		t.Fatalf("expected EipDeferred preserved across handoff, got %+v err=%v", saved, err)
	}
	// Standby is reclaimed before the restarted runner resumes; it must advance
	// to placement 2 instead of failing post-launch on the dead instance.
	fake.mu.Lock()
	fake.reclaimed = true
	fake.mu.Unlock()
	next, cont, err := runEc2ReplacementProvisionPhase(t.Context(), r, *saved, pd)
	if err != nil || !cont || next.Phase != core.Ec2ReplacementPhaseSwappingTarget {
		t.Fatalf("expected SwappingTarget after deferred handoff reclaim, got phase=%s cont=%v err=%v", next.Phase, cont, err)
	}
	if cleanups.Load() != 1 || launches.Load() != 1 || next.CurrentAttemptIndex != 1 {
		t.Fatalf("unexpected counts: cleanups=%d launches=%d index=%d", cleanups.Load(), launches.Load(), next.CurrentAttemptIndex)
	}
}

func TestEc2PreprovisionConfigChangePreservesRecordedSpotTermination(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	oldOp := f.newOp
	old, found, err := controller.LoadEc2Record(f.root, oldOp)
	if err != nil || !found {
		t.Fatal(err)
	}
	oldID := "i-old-cfg"
	old.InstanceID = &oldID
	old.Region = "us-east-1"
	old.LaunchSpec.Zones = []string{"us-east-1a"}
	old.LaunchSpec.InstanceTypes = []string{"c7i.large"}
	if err := old.Save(f.root); err != nil {
		t.Fatal(err)
	}
	// Record Spot termination without DestroyRequested (simulating a daemon
	// stop after recording termination and before committing Fencing).
	if err := recordSpotHostTerminatedLocked(old, f.root); err != nil {
		t.Fatal(err)
	}
	// Remove the target from config.toml so matches becomes false before restart.
	cfg, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.Targets, "spot")
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	standbyOp := strings.Repeat("e", 32)
	attempt, err := controller.Ec2PrepareInertAttemptLocked(f.root, standbyOp, "spot", "us-east-1", old.Account, nil, "rep-cfg-term:0", old.LaunchSpec)
	if err != nil {
		t.Fatal(err)
	}
	standbyID := "i-standby-cfg-term"
	attempt.InstanceID = &standbyID
	attempt.State = controller.Ec2RecordStateActive
	attempt.LaunchAcknowledged = true
	if err := attempt.Save(f.root); err != nil {
		t.Fatal(err)
	}

	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	ready := core.Ec2AttemptReady
	row := core.Ec2HostReplacementRecord{
		TargetName:                "spot",
		ReplacementID:             "rep-cfg-term",
		OldOperation:              oldOp,
		OldInstanceID:             oldID,
		Region:                    "us-east-1",
		Account:                   old.Account,
		Phase:                     core.Ec2ReplacementPhasePreprovisioning,
		StartedAt:                 stamp,
		UpdatedAt:                 stamp,
		CurrentAttemptOperation:   &standbyOp,
		CompletedNewOperation:     &standbyOp,
		CurrentAttemptDisposition: &ready,
		Placements:                []core.Ec2PlacementAttempt{{Zone: "us-east-1a", InstanceType: "c7i.large"}},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	r := testRuntimeStateFollowingStore(t)
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, running: true, allocated: 1}
	ec2ReplacementAWSFixture(t, fake)
	var cleanups atomic.Int32
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{recordsRoot: f.root, configPath: core.ConfigPath(), notify: func(string) {}})
	defer s.stop()
	pd := ec2ProvisionDeps{
		recordsRoot: f.root,
		configPath:  core.ConfigPath(),
		cloudFactory: func(ctx context.Context, r core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&r.Region, r.AwsProfile, fake)
		},
		cleanupLocked: func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record) error {
			cleanups.Add(1)
			return os.RemoveAll(filepath.Join(root, rec.Operation))
		},
		nowFunc: time.Now,
	}
	next, cont, err := s.runEc2ReplacementPreprovisionPhase(t.Context(), row, pd)
	if err != nil || !cont || next.Phase != core.Ec2ReplacementPhaseFencing {
		t.Fatalf("expected Fencing after config change with recorded Spot loss, got phase=%s cont=%v err=%v", next.Phase, cont, err)
	}
	if cleanups.Load() != 1 || next.CompletedNewOperation != nil || next.CurrentAttemptOperation != nil {
		t.Fatalf("expected standby dropped on config change: cleanups=%d next=%+v", cleanups.Load(), next)
	}

	// Verify recheckPausedStandby also advances to Fencing when Spot loss was recorded before config changed.
	pausedDisp := core.Ec2AttemptDispositionPreprovisionPaused
	pausedRow, changed, err := store.UpdateEc2HostReplacementCAS("spot", "rep-cfg-term", next.Phase, func(cur *core.Ec2HostReplacementRecord) error {
		cur.Phase = core.Ec2ReplacementPhasePaused
		cur.CurrentAttemptDisposition = &pausedDisp
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("reset to paused: changed=%v err=%v", changed, err)
	}
	wakes := make(chan string, 4)
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(_ context.Context, target string, _ bool) {
		select {
		case wakes <- target:
		default:
		}
	})
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatalf("startup recovery: %v", err)
	}
	select {
	case target := <-wakes:
		if target != oldOp {
			t.Fatalf("startup woke %q, want %s", target, oldOp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not wake paused replacement with recorded Spot loss after config change")
	}
	rechecked, handled, err := s.recheckPausedStandby(t.Context(), pausedRow)
	if err != nil || !handled || rechecked.Phase != core.Ec2ReplacementPhaseFencing {
		t.Fatalf("expected recheckPausedStandby to fence on recorded Spot loss after config change, got phase=%s handled=%v err=%v", rechecked.Phase, handled, err)
	}
}
