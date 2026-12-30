package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const ec2ImdsWatchScript = `t=$(curl --noproxy '*' -fsS --max-time 2 -X PUT http://169.254.169.254/latest/api/token -H 'X-aws-ec2-metadata-token-ttl-seconds: 120') || exit 76
[ -n "$t" ] || exit 76
i=0
while [ "$i" -lt 12 ]; do
  code=$(curl --noproxy '*' -sS --max-time 2 -o /dev/null -w '%{http_code}' -H "X-aws-ec2-metadata-token: $t" http://169.254.169.254/latest/meta-data/spot/instance-action) || exit 76
  if [ "$code" = "200" ]; then
    curl --noproxy '*' -sS --max-time 2 -H "X-aws-ec2-metadata-token: $t" http://169.254.169.254/latest/meta-data/spot/instance-action || true
    exit 0
  fi
  if [ "$code" != "404" ]; then
    exit 76
  fi
  i=$((i + 1))
  if [ "$i" -lt 12 ]; then
    sleep 5
  fi
done
exit 75`

type ec2ImdsWatcher struct {
	operation string
	cancel    context.CancelFunc
	recheck   bool
}

func (s *ec2ReplacementService) ensureImdsWatcher(operation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.imdsExecutorFactory == nil || s.ctx.Err() != nil {
		return
	}
	if current := s.imdsWatchers[operation]; current != nil {
		current.recheck = true
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	watcher := &ec2ImdsWatcher{operation: operation, cancel: cancel}
	s.imdsWatchers[operation] = watcher
	s.wg.Add(1)
	go s.runImdsWatcher(ctx, watcher)
}
func (s *ec2ReplacementService) stopImdsWatcher(operation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if watcher := s.imdsWatchers[operation]; watcher != nil {
		watcher.cancel()
		delete(s.imdsWatchers, operation)
	}
}
func (s *ec2ReplacementService) reconcileImdsWatchers(ctx context.Context) {
	cfg := WithConfigOf(s.state, func(c *core.Config) core.Config { return *c })
	for op := range ec2ConfiguredOperations(cfg, s.cfg.recordsRoot) {
		if ctx.Err() != nil {
			return
		}
		if _, ok := ec2ImdsMachine(cfg, s.cfg.recordsRoot, op); !ok {
			continue
		}
		rec, found, err := controller.LoadEc2Record(s.cfg.recordsRoot, op)
		if err == nil && (!found || !ec2ImdsRecordEligible(rec)) {
			continue
		}
		row, err := store.LoadEc2HostReplacementForOperation(op)
		if err == nil && row != nil && (ec2PreprovisionFenced(*row) || !core.Ec2ReplacementAllowsImdsWatcher(row.Phase) && !ec2StoppedBeforeConfirmation(row, rec)) {
			continue
		}
		s.ensureImdsWatcher(op)
	}
}
func (s *ec2ReplacementService) preprovisionNoticeTime(op string) (time.Time, *ec2RetryEpisode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	episode := s.preprovisionNoticed[op]
	if episode == nil {
		return time.Time{}, nil
	}
	started, ok := s.interruptionAt[op]
	if !ok || started.IsZero() {
		return s.cfg.nowFunc(), episode
	}
	if s.cfg.preprovisionNoticeTimeout > 0 && s.cfg.nowFunc().Sub(started) >= s.cfg.preprovisionNoticeTimeout {
		return time.Time{}, nil
	}
	return started, episode
}
func (s *ec2ReplacementService) hasPreprovisionNotice(op string) bool {
	_, episode := s.preprovisionNoticeTime(op)
	return episode != nil
}
func (s *ec2ReplacementService) hasActivePreprovisionNotice(op string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.preprovisionNoticed[op] != nil
}
func (s *ec2ReplacementService) expireUnclaimedPreprovisionNotice(op string) bool {
	if s.cfg.preprovisionNoticeTimeout <= 0 {
		return false
	}
	s.mu.Lock()
	pre := s.preprovisionNoticed[op] != nil
	started, ok := s.interruptionAt[op]
	s.mu.Unlock()
	if !pre || !ok || started.IsZero() || s.cfg.nowFunc().Sub(started) < s.cfg.preprovisionNoticeTimeout {
		return false
	}
	row, err := store.LoadEc2HostReplacementForOperation(op)
	// A replacement paused before fencing claimed this notice and still flushes
	// for it. The row says so before finishPreprovisionNotice settles the claim.
	if err != nil || (row != nil && (row.Phase == core.Ec2ReplacementPhasePreprovisioning || row.PausedBeforeFencing())) {
		return false
	}
	s.mu.Lock()
	expired := s.preprovisionNoticed[op] != nil && s.interruptionAt[op].Equal(started)
	if expired {
		delete(s.preprovisionNoticed, op)
		s.abortedNoticeDetail[op] = s.lastNoticeDetail[op]
		delete(s.interruptionNoticed, op)
		delete(s.interruptionAt, op)
	}
	s.mu.Unlock()
	return expired
}
func (s *ec2ReplacementService) hasAbortedPreprovisionNotice(op string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortedNoticeDetail[op] != ""
}
func (s *ec2ReplacementService) finishPreprovisionNotice(op string, phase core.Ec2HostReplacementPhase) {
	s.mu.Lock()
	delete(s.preprovisionNoticed, op)
	if phase == core.Ec2ReplacementPhasePreprovisionAborted {
		s.abortedNoticeDetail[op] = s.lastNoticeDetail[op]
		delete(s.interruptionNoticed, op)
		delete(s.interruptionAt, op)
	}
	s.mu.Unlock()
	if phase == core.Ec2ReplacementPhaseFencing {
		s.stopImdsWatcher(op)
	}
}
func (s *ec2ReplacementService) isInterruptionNoticed(op string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.interruptionNoticed[op]
	return ok
}

func (s *ec2ReplacementService) loadImdsConfig() (core.Config, error) {
	cfg, err := core.ConfigLoadFrom(s.cfg.configPath)
	if err != nil {
		return core.Config{}, fmt.Errorf("load configuration: %w", err)
	}
	if _, err := os.Stat(s.cfg.configPath); os.IsNotExist(err) {
		return WithConfigOf(s.state, func(c *core.Config) core.Config { return *c }), nil
	} else if err != nil {
		return core.Config{}, fmt.Errorf("stat configuration: %w", err)
	}
	return cfg, nil
}

// imdsAutoReplace is whether operation's host replaces itself after a Spot
// interruption: its record asks for it and its lineage's template is
// configured on it.
func (s *ec2ReplacementService) imdsAutoReplace(op string) bool {
	cfg, err := s.loadImdsConfig()
	if err != nil {
		slog.Warn("EC2 Spot watcher could not check automatic replacement configuration", "operation", op, "error", err)
		return false
	}
	record, found, err := controller.LoadEc2Record(s.cfg.recordsRoot, op)
	if err != nil {
		slog.Warn("EC2 Spot watcher could not check automatic replacement", "operation", op, "error", err)
		return false
	}
	return found && ec2BoundToOperation(cfg, s.cfg.recordsRoot, record.Target, op) && record.AutoReplace && record.LaunchSpec != nil && record.LaunchSpec.Runtime == controller.Ec2Runtime("podman")
}

func (s *ec2ReplacementService) wakeImdsReplacement(op string) {
	if s.imdsAutoReplace(op) {
		s.wakes.wake(op, true)
	}
}

// ec2ImdsTarget is what a watcher may act on: the host's SSH address, its
// running sessions, and the lineage its record names, for notices.
type ec2ImdsTarget struct {
	ssh      core.SshTarget
	sessions []string
	lineage  string
}

// imdsEligible reloads durable state off the UI and actor paths before every cycle.
// It distinguishes transient read errors (err != nil) from definitive ineligibility (ok == false, err == nil).
func (s *ec2ReplacementService) imdsEligible(ctx context.Context, op string) (ec2ImdsTarget, bool, error) {
	var empty ec2ImdsTarget
	if ctx.Err() != nil {
		return empty, false, nil
	}
	cfg, err := s.loadImdsConfig()
	if err != nil {
		return empty, false, err
	}
	identity := filepath.Join(s.cfg.recordsRoot, op, "id_ed25519")
	machine, ok := ec2ImdsMachine(cfg, s.cfg.recordsRoot, op)
	if !ok {
		return empty, false, nil
	}
	rec, found, err := controller.LoadEc2Record(s.cfg.recordsRoot, op)
	if err != nil {
		return empty, false, fmt.Errorf("read EC2 record %s: %w", op, err)
	}
	if !found || !ec2ImdsRecordEligible(rec) {
		return empty, false, nil
	}
	s.mu.Lock()
	_, suppressed := s.suppressed[op]
	s.mu.Unlock()
	row, err := store.LoadEc2HostReplacementForOperation(op)
	if err != nil {
		return empty, false, fmt.Errorf("load replacement row: %w", err)
	}
	if row != nil {
		if ec2PreprovisionFenced(*row) || !core.Ec2ReplacementAllowsImdsWatcher(row.Phase) && !ec2StoppedBeforeConfirmation(row, rec) {
			return empty, false, nil
		}
	} else if suppressed {
		return empty, false, nil
	}
	snapshot, err := s.state.indexedState()
	if err != nil {
		return empty, false, fmt.Errorf("load sessions: %w", err)
	}
	target := ec2ImdsTarget{lineage: rec.Target}
	active := false
	for session := range snapshot.records(snapshot.indexes.active) {
		if !ec2FenceMatches(session, identity) {
			continue
		}
		if session.State == core.SessionStateRunning {
			active = true
			target.sessions = append(target.sessions, session.ID)
		} else if (session.State == core.SessionStateDisconnected || session.State == core.SessionStateParked) && rec.AutoReplace && rec.LaunchSpec.Runtime == controller.Ec2Runtime("podman") && ec2BoundToOperation(cfg, s.cfg.recordsRoot, rec.Target, op) {
			active = true
		}
	}
	if !active || ctx.Err() != nil {
		return empty, false, nil
	}
	target.ssh = core.SshTargetFromSshConnection(&machine.SSH)
	return target, true, nil
}
func ec2ImdsBackoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 5 * time.Second
	}
	maxDelay := time.Minute
	if base > maxDelay {
		maxDelay = base
	}
	delay := base
	for i := 1; i < attempt && i <= 10 && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}
func ec2ImdsProbeDetail(out core.CommandOutput, err error) string {
	if err != nil {
		return err.Error()
	}
	stderr := strings.TrimSpace(string(out.Stderr))
	if stderr != "" {
		return fmt.Sprintf("exit %d: %s", out.Status, stderr)
	}
	return fmt.Sprintf("exit %d", out.Status)
}
func ec2ImdsWait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (s *ec2ReplacementService) runImdsWatcher(ctx context.Context, watcher *ec2ImdsWatcher) {
	key := watcher.operation
	defer s.wg.Done()
	defer watcher.cancel()
	defer func() {
		s.mu.Lock()
		if s.imdsWatchers[key] == watcher {
			delete(s.imdsWatchers, key)
		}
		s.mu.Unlock()
	}()
	op := watcher.operation
	// name is the lineage the record names, once an eligibility check read it.
	name := op
	eligible := func() (core.SshTarget, []string, bool, error) {
		target, ok, err := s.imdsEligible(ctx, op)
		if ok {
			name = target.lineage
		}
		return target.ssh, target.sessions, ok, err
	}
	clearRecheck := func() {
		s.mu.Lock()
		watcher.recheck = false
		s.mu.Unlock()
	}
	shouldRecheck := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() == nil && s.imdsWatchers[key] == watcher && watcher.recheck {
			watcher.recheck = false
			return true
		}
		if s.imdsWatchers[key] == watcher {
			delete(s.imdsWatchers, key)
		}
		return false
	}
	var lastErr, reportedErr string
	errAttempts := 0
	abortedAttempts := 0
	flushFailed := map[string]bool{}
	flushSessions := func(ids []string, timeout time.Duration) bool {
		if len(ids) == 0 {
			return true
		}
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		dispatchCtx, cancel := context.WithTimeout(ctx, timeout)
		results := make([]bool, len(ids))
		var wg sync.WaitGroup
		for index, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[index] = s.cfg.triggerLiveSync(dispatchCtx, id, "ec2_spot_interruption")
			}()
		}
		wg.Wait()
		cancel()
		if ctx.Err() != nil {
			return false
		}
		for index, id := range ids {
			if !results[index] {
				if !flushFailed[id] {
					flushFailed[id] = true
					slog.Warn("EC2 Spot interruption mirror flush could not be queued", "target_id", name, "operation", op, "session_id", id)
					s.emitNotice(l10n.F("Could not queue pre-termination mirror flush for session %s on %s; retrying.", id, name))
				}
			} else {
				delete(flushFailed, id)
			}
		}
		return true
	}
	for {
		clearRecheck()
		ssh, runningSessions, ok, eligErr := eligible()
		if eligErr != nil {
			if err := core.ReachTestHook("ec2_imds_eligibility_error"); err != nil {
				slog.Warn("EC2 interruption watcher test hook failed", "error", err)
			}
			errAttempts++
			detail := eligErr.Error()
			if detail != lastErr {
				slog.Warn("EC2 Spot interruption watcher eligibility check failed", "target_id", name, "operation", op, "error", detail)
				lastErr = detail
			}
			if !ec2ImdsWait(ctx, ec2ImdsBackoff(s.cfg.imdsRetryDelay, errAttempts)) {
				return
			}
			continue
		}
		if !ok {
			if core.TestHooksEnabled() {
				if err := core.ReachTestHook("ec2_imds_ineligible"); err != nil {
					slog.Warn("EC2 interruption watcher test hook failed", "error", err)
				}
			}
			if shouldRecheck() {
				continue
			}
			return
		}
		command := core.SSHProbeCommand(&ssh, []string{"sh", "-c", ec2ImdsWatchScript}, "watch EC2 Spot interruption notice")
		var out core.CommandOutput
		var err error
		// A durable notice survives daemon handoff even if SSH can no longer probe IMDS.
		resuming := s.hasActivePreprovisionNotice(op)
		if !resuming {
			out, err = s.cfg.imdsExecutorFactory(ctx).Execute(&command)
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil && out.Status == 75 {
			s.mu.Lock()
			delete(s.abortedNoticeDetail, op)
			s.mu.Unlock()
			if reportedErr != "" {
				slog.Info("EC2 Spot interruption monitoring resumed", "target_id", name, "operation", op)
				s.emitNotice(l10n.F("Spot interruption monitoring resumed for %s.", name))
			}
			lastErr = ""
			reportedErr = ""
			errAttempts = 0
			abortedAttempts = 0
			continue
		}
		if err != nil || out.Status != 0 {
			errAttempts++
			detail := ec2ImdsProbeDetail(out, err)
			if detail != lastErr {
				slog.Warn("EC2 Spot interruption probe failed", "target_id", name, "operation", op, "error", detail)
				lastErr = detail
			}
			if s.hasAbortedPreprovisionNotice(op) {
				s.wakeImdsReplacement(op)
			}
			_, liveSessions, stillOK, checkErr := eligible()
			if checkErr == nil && stillOK {
				if len(liveSessions) == 0 && s.imdsAutoReplace(op) {
					// Parked/disconnected sessions have no live relay to report a
					// disconnect if SSH fails before an IMDS notice is read.
					s.wakeImdsReplacement(op)
				} else if detail != reportedErr && len(liveSessions) > 0 {
					if s.imdsAutoReplace(op) {
						s.emitNotice(l10n.F("Spot interruption monitoring failed for %s (%s); automatic replacement still runs after disconnect.", name, detail))
					} else {
						s.emitNotice(l10n.F("Spot interruption monitoring failed for %s (%s); pre-termination mirror and keep flushes may not run.", name, detail))
					}
					reportedErr = detail
				}
			}
			if !ec2ImdsWait(ctx, ec2ImdsBackoff(s.cfg.imdsRetryDelay, errAttempts)) {
				return
			}
			continue
		}
		var sessions []string
		for {
			clearRecheck()
			var eligOK bool
			_, sessions, eligOK, eligErr = eligible()
			if eligErr != nil {
				slog.Warn("EC2 Spot interruption watcher could not refresh sessions after notice", "target_id", name, "operation", op, "error", eligErr)
				sessions = runningSessions
				break
			}
			if eligOK {
				break
			}
			if !shouldRecheck() {
				return
			}
		}
		action, actionTime, parsed := core.ParseEc2SpotInstanceAction(out.Stdout)
		noticeKey := strings.TrimSpace(string(out.Stdout))
		if stamp := strings.TrimSpace(actionTime); stamp != "" {
			noticeKey = strings.ToLower(action) + "|" + stamp
		}
		pre := parsed && core.Ec2SpotActionTriggersPreprovision(action) && s.imdsAutoReplace(op)
		s.mu.Lock()
		if ctx.Err() != nil || s.imdsWatchers[key] != watcher {
			s.mu.Unlock()
			return
		}
		if resuming && s.preprovisionNoticed[op] == nil {
			// The notice was cleared during the eligibility refresh. Probe again
			// instead of treating the skipped SSH command as an empty notice.
			s.mu.Unlock()
			continue
		}
		if pre && noticeKey == s.abortedNoticeDetail[op] {
			s.mu.Unlock()
			abortedAttempts++
			roundStart := time.Now()
			// Suppress another speculative standby for the same notice while
			// still flushing mirrors and waking AWS confirmation until IMDS
			// clears the notice or AWS confirms termination.
			s.wakeImdsReplacement(op)
			wait := ec2ImdsBackoff(s.cfg.imdsRetryDelay, abortedAttempts)
			if !flushSessions(sessions, wait) {
				return
			}
			if remaining := wait - time.Since(roundStart); remaining > 0 {
				if !ec2ImdsWait(ctx, remaining) {
					return
				}
			}
			continue
		}
		abortedAttempts = 0
		clear(flushFailed)
		_, seen := s.interruptionNoticed[op]
		if !seen {
			s.interruptionNoticed[op] = struct{}{}
			s.interruptionAt[op] = s.cfg.nowFunc()
			s.lastNoticeDetail[op] = noticeKey
			if pre {
				s.preprovisionNoticed[op] = &ec2RetryEpisode{}
			}
		}
		started := s.interruptionAt[op]
		s.mu.Unlock()
		if !seen {
			slog.Info("EC2 Spot interruption notice received", "target_id", name, "operation", op, "action", action, "action_time", actionTime, "detail", strings.TrimSpace(string(out.Stdout)))
			if pre {
				s.wakes.wake(op, true)
				s.emitNotice(l10n.F("Spot interruption notice received for %s; flushing session mirrors and checking replacement eligibility.", name))
			} else {
				s.emitNotice(l10n.F("Spot interruption notice received for %s; flushing session mirrors before termination.", name))
			}
		}
		lastFlushErr := ""
		fallbackAttempts := 0
		for {
			if ctx.Err() != nil {
				return
			}
			if !s.isInterruptionNoticed(op) || s.expireUnclaimedPreprovisionNotice(op) {
				break
			}
			roundStart := time.Now()
			wait := s.cfg.imdsFlushInterval
			dispatchTimeout := s.cfg.imdsFlushInterval
			elapsed := s.cfg.nowFunc().Sub(started)
			if elapsed >= s.cfg.imdsFallbackWakeDelay {
				fallbackAttempts++
				s.wakeImdsReplacement(op)
				wait = ec2ImdsBackoff(s.cfg.imdsFlushInterval, fallbackAttempts)
			} else if untilFallback := s.cfg.imdsFallbackWakeDelay - elapsed; untilFallback < wait {
				wait = untilFallback
				if untilFallback < dispatchTimeout {
					dispatchTimeout = untilFallback
				}
			}
			if s.cfg.preprovisionNoticeTimeout > 0 && s.hasActivePreprovisionNotice(op) {
				if untilExpiry := s.cfg.preprovisionNoticeTimeout - elapsed; untilExpiry > 0 && untilExpiry < wait {
					wait = untilExpiry
					if untilExpiry < dispatchTimeout {
						dispatchTimeout = untilExpiry
					}
				}
			}
			if !flushSessions(sessions, dispatchTimeout) {
				return
			}
			if remaining := wait - time.Since(roundStart); remaining > 0 {
				if !ec2ImdsWait(ctx, remaining) {
					return
				}
			}
			for {
				clearRecheck()
				nextSessions, eligOK, eligErr := func() ([]string, bool, error) {
					_, sList, ok, err := eligible()
					return sList, ok, err
				}()
				if eligErr != nil {
					if detail := eligErr.Error(); detail != lastFlushErr {
						slog.Warn("EC2 Spot interruption watcher flush check failed", "target_id", name, "operation", op, "error", detail)
						lastFlushErr = detail
					}
					break
				}
				lastFlushErr = ""
				if eligOK {
					sessions = nextSessions
					break
				}
				if !shouldRecheck() {
					return
				}
			}
		}
	}
}
