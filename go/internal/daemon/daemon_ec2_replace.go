package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

const ec2ReplacementUnreachableDebounce = 30 * time.Second

type ec2ReplacementServiceConfig struct {
	keepS3CleanupFunc                                        func(context.Context, string, *core.RecoveryGate, core.CommandExecutor) (bool, error)
	recordsRoot, configPath                                  string
	debounce, preprovisionNoticeTimeout                      time.Duration
	preprovisionConfirmPollInterval                          time.Duration
	imdsExecutorFactory                                      func(context.Context) core.CommandExecutor
	triggerLiveSync                                          func(context.Context, string, string) bool
	imdsRetryDelay, imdsFlushInterval, imdsFallbackWakeDelay time.Duration
	retryBaseBackoff, retryMaxBackoff                        time.Duration
	cloudFactory                                             func(context.Context, string, *string) *controller.Ec2Cloud
	executorFactory                                          func(context.Context) core.CommandExecutor
	provisionLocked                                          func(context.Context, string, *controller.Ec2Cloud, core.CommandExecutor, controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error)
	cleanupLocked                                            func(context.Context, string, string, *controller.Ec2Cloud, *controller.Ec2Record) error
	resumeFunc                                               func(context.Context, core.Ec2ResumeCandidate, string, string, string) (ec2HostResumeOutcome, error)
	prestageFunc                                             func(context.Context, core.Ec2HostReplacementRecord)
	isAttached                                               func(context.Context, string) (bool, error)
	newID                                                    func() (string, error)
	nowFunc                                                  func() time.Time
	notify                                                   func(string)
}
type ec2ReplacementService struct {
	state                  *RuntimeState
	cfg                    ec2ReplacementServiceConfig
	ctx                    context.Context
	cancel                 context.CancelFunc
	wakes                  *ec2ReplacementWakes
	wg                     sync.WaitGroup
	mu                     sync.Mutex
	deadHostRetirementWake *async.Notify
	unreadableRecheckWake  *async.Notify
	pendingDeadHosts       map[string]map[string]struct{}
	suppressed             map[string]struct{}
	retries                map[string]ec2RetryEpisode
	probeFailures          map[string]string
	imdsWatchers           map[string]*ec2ImdsWatcher
	interruptionNoticed    map[string]struct{}
	preprovisionNoticed    map[string]*ec2RetryEpisode // Claim retries survive the runner reset after a healthy Spot check.
	lastNoticeDetail       map[string]string
	abortedNoticeDetail    map[string]string
	interruptionAt         map[string]time.Time
}

func spawnEc2ReplacementService(r *RuntimeState, ctx context.Context) *ec2ReplacementService {
	return newEc2ReplacementServiceWithConfig(r, ctx, ec2ReplacementServiceConfig{imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	}})
}
func newEc2ReplacementServiceWithConfig(r *RuntimeState, parent context.Context, c ec2ReplacementServiceConfig) *ec2ReplacementService {
	if c.recordsRoot == "" {
		c.recordsRoot = core.Ec2RecordsDir()
	}
	if c.configPath == "" {
		c.configPath = core.ConfigPath()
	}
	if c.nowFunc == nil {
		c.nowFunc = time.Now
	}
	if c.preprovisionConfirmPollInterval == 0 {
		c.preprovisionConfirmPollInterval = 15 * time.Second
	}
	if c.preprovisionNoticeTimeout == 0 {
		// Allow the two-minute Spot warning window plus shutdown and API propagation.
		c.preprovisionNoticeTimeout = 5 * time.Minute
	}
	if c.debounce == 0 {
		c.debounce = ec2ReplacementUnreachableDebounce
	}
	if c.retryBaseBackoff == 0 {
		c.retryBaseBackoff = 5 * time.Second
	}
	if c.retryMaxBackoff == 0 {
		c.retryMaxBackoff = 5 * time.Minute
	}
	if c.imdsRetryDelay == 0 {
		c.imdsRetryDelay = 5 * time.Second
	}
	if c.imdsFlushInterval == 0 {
		c.imdsFlushInterval = 20 * time.Second
	}
	if c.imdsFallbackWakeDelay == 0 {
		c.imdsFallbackWakeDelay = 125 * time.Second
	}
	if c.triggerLiveSync == nil {
		c.triggerLiveSync = r.sessionManager.TriggerLiveSync
	}
	if c.notify == nil {
		c.notify = func(m string) { r.pushNotice("", m) }
	}
	if c.resumeFunc == nil {
		c.resumeFunc = r.resumeSessionForHostReplacement
	}
	if c.executorFactory == nil {
		c.executorFactory = func(ctx context.Context) core.CommandExecutor {
			return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		}
	}
	if c.cloudFactory == nil {
		c.cloudFactory = func(ctx context.Context, region string, p *string) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&region, p, c.executorFactory(ctx))
		}
	}
	ctx, cancel := context.WithCancel(parent)
	s := &ec2ReplacementService{state: r, cfg: c, ctx: ctx, cancel: cancel, suppressed: map[string]struct{}{}, retries: map[string]ec2RetryEpisode{}, probeFailures: map[string]string{}, imdsWatchers: map[string]*ec2ImdsWatcher{}, interruptionNoticed: map[string]struct{}{}, preprovisionNoticed: map[string]*ec2RetryEpisode{}, lastNoticeDetail: map[string]string{}, abortedNoticeDetail: map[string]string{}, interruptionAt: map[string]time.Time{}}
	s.deadHostRetirementWake = async.NewNotify()
	s.pendingDeadHosts = make(map[string]map[string]struct{})
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.runDeadHostRetirement() }()
	s.wakes = newEc2ReplacementWakes(ctx, c.debounce, s.runOperation)
	if r != nil && r.ec2ImdsReconcile != nil && c.imdsExecutorFactory != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for r.ec2ImdsReconcile.Notified(s.ctx) == nil {
				s.reconcileImdsWatchers(s.ctx)
			}
		}()
	}
	s.unreadableRecheckWake = async.NewNotify()
	if r != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			warned := map[string]string{}
			s.runEc2Cleanup(s.unreadableRecheckWake, func(ctx context.Context) bool { return r.recheckUnreadableEc2Operations(ctx, warned) })
		}()
	}
	if r != nil && r.keepS3CleanupWake != nil {
		if s.cfg.keepS3CleanupFunc == nil {
			s.cfg.keepS3CleanupFunc = controller.PurgeRetiredSessionKeepS3
		}
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.runKeepS3Cleanup() }()
	}
	return s
}
func (s *ec2ReplacementService) stop() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wakes.stop()
	s.wg.Wait()
}
func (s *ec2ReplacementService) emitNotice(m string) { s.cfg.notify(m) }
func (s *ec2ReplacementService) claimEIPDeps() ec2ClaimEIPDeps {
	return ec2ClaimEIPDeps{preprovisionNoticeTime: s.preprovisionNoticeTime, recordsRoot: s.cfg.recordsRoot, configPath: s.cfg.configPath, cloudFactory: s.cfg.cloudFactory, executorFactory: s.cfg.executorFactory, isAttached: s.cfg.isAttached, newID: s.cfg.newID, nowFunc: s.cfg.nowFunc, notify: s.emitNotice, scheduleRecheck: s.wakes.schedule, isSuppressed: func(op string) bool { s.mu.Lock(); defer s.mu.Unlock(); _, ok := s.suppressed[op]; return ok }, suppress: func(op string) { s.mu.Lock(); defer s.mu.Unlock(); s.suppressed[op] = struct{}{} }}
}
func (s *ec2ReplacementService) prestage(ctx context.Context, row core.Ec2HostReplacementRecord) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if s.cfg.prestageFunc != nil {
			s.cfg.prestageFunc(ctx, row)
			return
		}
		if row.CompletedNewOperation == nil {
			return
		}
		rec, ok, err := controller.LoadEc2Record(s.cfg.recordsRoot, *row.CompletedNewOperation)
		if err != nil || !ok || rec.Platform == nil {
			return
		}
		cfg := WithConfigOf(s.state, func(c *core.Config) core.Config { return *c })
		binding, ok := cfg.Ec2ManagedBinding(row.TargetName, s.cfg.recordsRoot)
		if !ok || binding.Operation != *row.CompletedNewOperation {
			return
		}
		ssh := core.SshTargetFromSshConnection(&binding.Machine.SSH)
		arch := "aarch64"
		if *rec.Platform == "linux/amd64" {
			arch = "x86_64"
		}
		if err := workerstaging.PrestageHostContainerWorker(s.cfg.executorFactory(ctx), &ssh, targets.TargetPlatform{Os: targets.TargetOsLinux, Architecture: arch}); err != nil && ctx.Err() == nil {
			slog.Warn("EC2 replacement worker prestage failed", "target_id", row.TargetName, "error", err)
		}
	}()
}

// ec2RetryEpisode is an operation's retry state since its replacement last
// changed state. A failure that repeats the previous one, and the retry that
// follows it, are logged at DEBUG: the episode already reported them. The
// retry consumes repeated, so a later retry without a failure logs at INFO.
type ec2RetryEpisode struct {
	attempts int
	failure  string
	repeated bool
}

// resetRetry ends the operation's retry episode after a state change, so the
// next failure is reported again.
func (s *ec2ReplacementService) resetRetry(operation string) {
	s.mu.Lock()
	delete(s.retries, operation)
	delete(s.probeFailures, operation)
	s.mu.Unlock()
	s.wakes.clearRetry(operation)
}
func (s *ec2ReplacementService) scheduleInFlightRetry(ctx context.Context, operation string) {
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return
	}
	current, err := store.LoadEc2HostReplacementForOperation(operation)
	if err == nil && (current == nil || !current.Phase.IsInFlight()) {
		s.resetRetry(operation)
		return
	}
	s.scheduleRetry(ctx, operation, false)
}
func (s *ec2ReplacementService) scheduleRetry(ctx context.Context, operation string, hint bool) {
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return
	}
	s.mu.Lock()
	episode := s.retries[operation]
	episode.attempts++
	repeated := episode.repeated
	episode.repeated = false
	s.retries[operation] = episode
	s.mu.Unlock()
	attempt := episode.attempts
	delay := s.cfg.retryBaseBackoff
	for i := 1; i < attempt && i <= 10 && delay < s.cfg.retryMaxBackoff; i++ {
		if delay > s.cfg.retryMaxBackoff/2 {
			delay = s.cfg.retryMaxBackoff
			break
		}
		delay *= 2
	}
	if delay > s.cfg.retryMaxBackoff {
		delay = s.cfg.retryMaxBackoff
	}
	level := slog.LevelInfo
	if repeated {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "EC2 replacement retry scheduled", "operation", operation, "attempt", attempt, "delay_ms", delay.Milliseconds())
	s.wakes.scheduleRetry(operation, delay, hint)
}

// runOperation drives the replacement of operation's host. The operation is
// the key of every wake and retry; the row it finds or claims names the lineage.
func (s *ec2ReplacementService) runOperation(ctx context.Context, operation string, hint bool) {
	row, err := store.LoadEc2HostReplacementForOperation(operation)
	if err != nil {
		s.logError(ctx, operation, err)
		s.scheduleRetry(ctx, operation, hint)
		return
	}
	s.trackReleasedFence(row)
	if row != nil && row.PausedBeforeFencing() {
		next, handled, e := s.recheckPausedStandby(ctx, *row)
		if e != nil {
			s.logError(ctx, operation, e)
			s.scheduleRetry(ctx, operation, hint)
			return
		}
		if handled {
			if next.Phase != core.Ec2ReplacementPhaseFencing {
				s.logError(ctx, operation, nil)
				return
			}
			row = &next
		}
	}
	if row == nil || !row.Phase.IsInFlight() {
		res, e := claimEc2HostReplacement(ctx, s.state, operation, hint, s.claimEIPDeps())
		if e != nil {
			s.logError(ctx, operation, e)
			s.scheduleRetry(ctx, operation, hint)
			return
		}
		if res.Busy {
			// An earlier host's replacement of this lineage is still running.
			s.scheduleRetry(ctx, operation, hint)
			return
		}
		s.resetRetry(operation)
		if !res.Claimed {
			return
		}
		row = &res.Row
	}
	if row.Phase != core.Ec2ReplacementPhasePreprovisioning {
		s.stopImdsWatcher(row.OldOperation)
	}
	defer func() {
		if err == nil && row != nil && row.Phase == core.Ec2ReplacementPhasePreprovisioning && ctx.Err() == nil && !core.UpgradeIsDraining() {
			s.wakes.scheduleRetry(operation, s.cfg.preprovisionConfirmPollInterval, false)
		} else if err != nil && row != nil && row.PausedBeforeFencing() {
			s.scheduleRetry(ctx, operation, false)
		} else {
			s.scheduleInFlightRetry(ctx, operation)
		}
	}()
	cloud := func(ctx context.Context, r core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
		return s.cfg.cloudFactory(ctx, r.Region, r.AwsProfile)
	}
	pd := ec2ProvisionDeps{recordsRoot: s.cfg.recordsRoot, configPath: s.cfg.configPath, cloudFactory: cloud, executorFactory: s.cfg.executorFactory, provisionLocked: s.cfg.provisionLocked, cleanupLocked: s.cfg.cleanupLocked, newID: s.cfg.newID, nowFunc: s.cfg.nowFunc, notify: s.emitNotice}
	sd := ec2SwapCleanDeps{recordsRoot: s.cfg.recordsRoot, configPath: s.cfg.configPath, cloudFactory: cloud, executorFactory: s.cfg.executorFactory, prestageFunc: s.prestage, nowFunc: s.cfg.nowFunc, notify: s.emitNotice}
	for row != nil && row.Phase.IsInFlight() {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return
		}
		prevPhase, prevUpdatedAt := row.Phase, row.UpdatedAt
		var next core.Ec2HostReplacementRecord
		var cont bool
		switch row.Phase {
		case core.Ec2ReplacementPhasePreprovisioning:
			next, cont, err = s.runEc2ReplacementPreprovisionPhase(ctx, *row, pd)
			if next.ReplacementID == row.ReplacementID && next.Phase != prevPhase {
				s.finishPreprovisionNotice(row.OldOperation, next.Phase)
				row = &next
			}
		case core.Ec2ReplacementPhaseFencing:
			next, cont, err = runEc2ReplacementFencingPhase(ctx, s.state, *row, ec2FencingDeps{recordsRoot: s.cfg.recordsRoot, nowFunc: s.cfg.nowFunc, notify: s.emitNotice})
		case core.Ec2ReplacementPhaseReleasingOldEIP:
			next, cont, err = runEc2ReplacementReleaseEIPPhase(ctx, s.state, *row, s.claimEIPDeps())
		case core.Ec2ReplacementPhaseProvisioning:
			next, cont, err = runEc2ReplacementProvisionPhase(ctx, s.state, *row, pd)
		case core.Ec2ReplacementPhaseSwappingTarget:
			next, cont, err = runEc2ReplacementSwapPhase(ctx, s.state, *row, sd)
		case core.Ec2ReplacementPhaseResumingSessions:
			err = s.state.resumeEc2ReplacementSessions(ctx, *row, s.cfg.resumeFunc)
			if err == nil {
				var reloaded *core.Ec2HostReplacementRecord
				reloaded, err = store.LoadEc2HostReplacement(row.TargetName)
				if err == nil && reloaded != nil && reloaded.ReplacementID == row.ReplacementID {
					if reloaded.Phase != prevPhase || reloaded.UpdatedAt != prevUpdatedAt {
						s.resetRetry(operation)
					}
					s.trackReleasedFence(reloaded)
					row = reloaded
					continue
				}
			}
			s.logError(ctx, operation, err)
			return
		case core.Ec2ReplacementPhaseCleaningOldHost:
			var updated core.Ec2HostReplacementRecord
			updated, err = runEc2ReplacementCleanOldHostPhase(ctx, *row, sd)
			s.trackReleasedFence(&updated)
			s.logError(ctx, operation, err)
			if err == nil && updated.Phase == core.Ec2ReplacementPhaseCompleted && updated.CompletedNewOperation != nil {
				s.ensureImdsWatcher(*updated.CompletedNewOperation)
			}
			return
		default:
			return
		}
		if next.ReplacementID != "" && next.Phase.IsTerminal() {
			s.state.settleTerminalEc2ReplacementAdmission(s.cfg.recordsRoot, next)
		}
		s.trackReleasedFence(&next)
		if next.ReplacementID != "" && (next.Phase != prevPhase || next.UpdatedAt != prevUpdatedAt) {
			s.resetRetry(operation)
		}
		if err != nil || !cont {
			s.logError(ctx, operation, err)
			return
		}
		row = &next
	}
}

// logError reports the outcome of a step of the operation's replacement. A
// failure is logged at WARN once per episode and error, and at DEBUG while it
// repeats; a step without error ends the repeat.
func (s *ec2ReplacementService) logError(ctx context.Context, operation string, err error) {
	if ec2ReplacementFailureExpected(ctx, err) {
		return
	}
	s.mu.Lock()
	episode, known := s.retries[operation]
	episode.repeated = ec2FailureRepeats(&episode.failure, err)
	if err != nil || known {
		s.retries[operation] = episode
	}
	s.mu.Unlock()
	logEc2ReplacementFailure(ctx, operation, err, episode.repeated)
}

// logProbeError reports the outcome of a Spot interruption probe of the
// operation's old host while a standby is provisioned. Probes keep their own
// failure memory: a healthy probe must not end the runner's repeat, and a
// failing probe must not hide the runner's.
func (s *ec2ReplacementService) logProbeError(ctx context.Context, operation string, err error) {
	if ec2ReplacementFailureExpected(ctx, err) {
		return
	}
	s.mu.Lock()
	last := s.probeFailures[operation]
	repeated := ec2FailureRepeats(&last, err)
	if last != "" {
		s.probeFailures[operation] = last
	} else {
		delete(s.probeFailures, operation)
	}
	s.mu.Unlock()
	logEc2ReplacementFailure(ctx, operation, err, repeated)
}

// ec2ReplacementFailureExpected reports a failure caused by cancellation,
// shutdown or upgrade handoff, which is neither logged nor remembered.
func ec2ReplacementFailureExpected(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || isUpgradeHandoffRefusal(err) || core.IsRuntimeShuttingDown(err) || core.UpgradeIsDraining())
}

// ec2FailureRepeats records err as the latest failure in last and reports
// whether it repeats the previous one. AWS request IDs differ on every call,
// so they are left out of the comparison. A nil err clears last.
func ec2FailureRepeats(last *string, err error) bool {
	key := controller.StableAwsErrorKey(err)
	repeated := err != nil && key != "" && key == *last
	*last = key
	return repeated
}

func logEc2ReplacementFailure(ctx context.Context, operation string, err error, repeated bool) {
	if err == nil {
		return
	}
	slog.Log(ctx, ec2FailureLevel(repeated), "EC2 replacement failed", "operation", operation, "error", err)
}

func ec2FailureLevel(repeated bool) slog.Level {
	if repeated {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}
func (s *ec2ReplacementService) startStartupRecovery() {
	s.state.wakeKeepS3Cleanup()
	// Startup hydration is the only source of unreadable markers.
	s.unreadableRecheckWake.NotifyOne()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.runStartupRecovery(s.ctx); err != nil && s.ctx.Err() == nil {
			slog.Warn("EC2 replacement startup recovery failed", "error", err)
		}
	}()
}

// ec2ConfiguredOperations is the set of managed operations whose key some
// configured SSH machine holds.
func ec2ConfiguredOperations(cfg core.Config, recordsRoot string) map[string]struct{} {
	configured := map[string]struct{}{}
	for _, m := range cfg.Machines {
		ssh, ok := m.(core.MachineSsh)
		if !ok || ssh.SSH.IdentityFile == nil {
			continue
		}
		if op := core.Ec2RecordOperation(*ssh.SSH.IdentityFile, recordsRoot); op != "" {
			configured[op] = struct{}{}
		}
	}
	return configured
}

func (s *ec2ReplacementService) runStartupRecovery(ctx context.Context) error {
	released, err := store.ListReleasedEc2ReplacementOldOperations()
	if err != nil {
		return err
	}
	for _, op := range released {
		s.trackDeadHostRetirement(filepath.Join(s.cfg.recordsRoot, op, "id_ed25519"))
	}
	rows, err := store.ListInFlightEc2HostReplacements()
	if err != nil {
		return err
	}
	owned := map[string]struct{}{}
	replacingOldOps := map[string]struct{}{}
	toWake := map[string]struct{}{}
	for _, r := range rows {
		toWake[r.OldOperation] = struct{}{}
		owned[r.OldOperation] = struct{}{}
		if r.Phase == core.Ec2ReplacementPhasePreprovisioning && !ec2PreprovisionFenced(r) {
			s.mu.Lock()
			s.interruptionNoticed[r.OldOperation] = struct{}{}
			s.interruptionAt[r.OldOperation], _ = time.Parse(time.RFC3339Nano, r.StartedAt)
			s.preprovisionNoticed[r.OldOperation] = &ec2RetryEpisode{}
			s.mu.Unlock()
		} else {
			replacingOldOps[r.OldOperation] = struct{}{}
		}
		if r.CurrentAttemptOperation != nil {
			owned[*r.CurrentAttemptOperation] = struct{}{}
		}
		if r.CompletedNewOperation != nil {
			owned[*r.CompletedNewOperation] = struct{}{}
		}
	}
	defer func() {
		if ctx.Err() == nil {
			for operation := range toWake {
				s.wakes.wake(operation, false)
			}
		}
	}()
	cfg, err := core.ConfigLoadFrom(s.cfg.configPath)
	if err != nil {
		return err
	}
	if _, err = os.Stat(s.cfg.configPath); errors.Is(err, os.ErrNotExist) {
		cfg = WithConfigOf(s.state, func(c *core.Config) core.Config { return *c })
	} else if err != nil {
		return err
	}
	configured := ec2ConfiguredOperations(cfg, s.cfg.recordsRoot)
	records, failures, err := controller.Ec2RecordsTolerant(s.cfg.recordsRoot)
	if err != nil {
		return err
	}
	for _, failure := range failures {
		slog.Warn("could not scan EC2 record", "operation", failure.Operation, "path", failure.Path, "error", failure.Err)
	}
	// Records awaiting cleanup still warrant notices, but only an armed
	// host can be woken for a new Spot claim.
	activeRecords := map[string]bool{}
	for _, rec := range records {
		if rec.State == controller.Ec2RecordStateCleanedUp {
			continue
		}
		op := rec.Operation
		activeRecords[op] = !rec.DestroyRequested && rec.State == controller.Ec2RecordStateActive
		if _, ok := configured[op]; !ok || !activeRecords[op] {
			continue
		}
		terminated, e := store.IsEc2OperationTerminated(op)
		if e != nil {
			return e
		}
		if !terminated {
			continue
		}
		replacingOldOps[op] = struct{}{}
		existing, e := store.LoadEc2HostReplacementForOperation(op)
		if e != nil {
			return e
		}
		if existing == nil || existing.Phase == core.Ec2ReplacementPhasePreprovisionAborted {
			toWake[op] = struct{}{}
		}
	}
	surfacedOps := map[string]struct{}{}
	// A saved failure is surfaced while some machine still holds the key,
	// whether or not its template is still enabled.
	isConfigured := func(op string) bool { _, ok := configured[op]; return ok }
	attention, err := store.ListAttentionEc2HostReplacements()
	if err != nil {
		return err
	}
	for _, row := range attention {
		if activeRecords[row.OldOperation] && row.PausedBeforeFencing() {
			wake := isConfigured(row.OldOperation)
			if !wake {
				terminated, e := store.IsEc2OperationTerminated(row.OldOperation)
				if e != nil {
					return e
				}
				wake = terminated
			}
			if wake {
				toWake[row.OldOperation] = struct{}{}
			}
		}
		if row.LastError == nil || *row.LastError == "" {
			continue
		}
		if isConfigured(row.OldOperation) {
			s.emitNotice(*row.LastError)
			if row.CurrentAttemptOperation != nil && strings.Contains(*row.LastError, *row.CurrentAttemptOperation) {
				surfacedOps[*row.CurrentAttemptOperation] = struct{}{}
			}
			if row.CompletedNewOperation != nil && strings.Contains(*row.LastError, *row.CompletedNewOperation) {
				surfacedOps[*row.CompletedNewOperation] = struct{}{}
			}
		} else if row.Phase == core.Ec2ReplacementPhaseCompleted && row.CompletedNewOperation != nil && isConfigured(*row.CompletedNewOperation) {
			if _, active := activeRecords[row.OldOperation]; active {
				s.emitNotice(*row.LastError)
				surfacedOps[row.OldOperation] = struct{}{}
			}
		}
	}
	for _, rec := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, configuredHere := configured[rec.Operation]
		if _, watchable := ec2ImdsMachine(cfg, s.cfg.recordsRoot, rec.Operation); watchable && ec2ImdsRecordEligible(&rec) {
			if _, replacing := replacingOldOps[rec.Operation]; !replacing {
				s.ensureImdsWatcher(rec.Operation)
			}
		}
		if rec.State != controller.Ec2RecordStateCleanedUp && !configuredHere {
			_, isOwned := owned[rec.Operation]
			_, surfaced := surfacedOps[rec.Operation]
			if !isOwned && !surfaced {
				s.emitNotice(l10n.F("EC2 operation %s (%s) in region %s is not configured and requires manual cleanup: mj ec2 destroy %s --region %s", rec.Operation, rec.Target, rec.Region, rec.Operation, rec.Region))
			}
		}
	}
	return nil
}
func (r *RuntimeState) setEc2ReplacementService(s *ec2ReplacementService) { r.ec2Replacement.Store(s) }

// ec2ReplacementSessionOperation is the operation replacement acts on for the
// session's host. A recorded placement decides by its own connection; only a
// session with none recorded asks the machine its template resolves to.
// Empty when that connection's key names no operation a record can exist for.
func (r *RuntimeState) ec2ReplacementSessionOperation(id, recordsRoot string) string {
	return withOwner(r, func(o *runtimeStateOwner) string {
		c := o.controller()
		session, ok := c.State.Sessions.Get(id)
		if !ok {
			return ""
		}
		var ssh core.SshConnection
		if session.TargetRuntime != nil {
			connection, ok := session.TargetRuntime.Connection.(core.TargetConnectionSsh)
			if !ok {
				return ""
			}
			ssh = connection.SSH
		} else {
			machineID, ok := c.Config.TemplateMachineID(session.TargetTemplateID)
			if !ok {
				return ""
			}
			machine, ok := c.Config.Machines[machineID].(core.MachineSsh)
			if !ok {
				return ""
			}
			ssh = machine.SSH
		}
		if ssh.IdentityFile == nil {
			return ""
		}
		return core.Ec2RecordOperation(*ssh.IdentityFile, recordsRoot)
	})
}
func (r *RuntimeState) NotifySessionUnreachable(id string) {
	if s := r.ec2Replacement.Load(); s != nil {
		if op := r.ec2ReplacementSessionOperation(id, s.cfg.recordsRoot); op != "" {
			if s.isInterruptionNoticed(op) {
				s.wakeImdsReplacement(op)
			} else {
				s.wakes.unreachable(op)
			}
		}
	}
}
func (r *RuntimeState) NotifySessionReconnected(id string) {
	if s := r.ec2Replacement.Load(); s != nil {
		if op := r.ec2ReplacementSessionOperation(id, s.cfg.recordsRoot); op != "" {
			s.wakes.reconnected(op)
			s.ensureImdsWatcher(op)
		}
	}
}
